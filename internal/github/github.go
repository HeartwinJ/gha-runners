// Package github is a minimal GitHub REST client authenticated as the GitHub App installation,
// used to find queued jobs the scale set should be serving (the stuck-job check).
package github

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Client calls the REST API as an App installation. Safe for concurrent use.
type Client struct {
	api            string // https://api.github.com or https://<ghes>/api/v3
	owner, repo    string // repo is empty for an organization
	appID          string // client ID or numeric App ID (JWT issuer)
	installationID int64
	key            *rsa.PrivateKey
	http           *http.Client

	calls atomic.Int64

	mu      sync.Mutex
	token   string
	expires time.Time
}

// New parses the registration URL (https://github.com/<org>[/<repo>]) and the App credentials.
func New(registrationURL, appID string, installationID int64, privateKeyPEM string) (*Client, error) {
	u, err := url.Parse(registrationURL)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" || len(parts) > 2 {
		return nil, fmt.Errorf("registration URL %q: want https://<host>/<org> or /<org>/<repo>", registrationURL)
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(privateKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("app private key: %w", err)
	}
	api := "https://api.github.com"
	if !strings.EqualFold(u.Host, "github.com") {
		api = u.Scheme + "://" + u.Host + "/api/v3"
	}
	c := &Client{api: api, owner: parts[0], appID: appID, installationID: installationID, key: key,
		http: &http.Client{Timeout: 30 * time.Second}}
	if len(parts) == 2 {
		c.repo = parts[1]
	}
	return c, nil
}

// QueuedJob is a job waiting for a runner.
type QueuedJob struct {
	ID       int64     `json:"id"`
	Repo     string    `json:"repo"`
	Workflow string    `json:"workflow"`
	Name     string    `json:"name"`
	Labels   []string  `json:"labels"`
	Created  time.Time `json:"created"`
	URL      string    `json:"url"`
}

// QueuedJobs lists queued jobs whose runs-on labels are all among labels (case-insensitive): the
// jobs a runner with those labels could take. Covers queued runs and in-progress runs (later jobs
// of a running workflow wait while the run itself is in progress).
func (c *Client) QueuedJobs(ctx context.Context, labels []string) ([]QueuedJob, error) {
	have := map[string]bool{}
	for _, l := range labels {
		have[strings.ToLower(l)] = true
	}
	repos, err := c.repos(ctx)
	if err != nil {
		return nil, err
	}
	var out []QueuedJob
	for _, repo := range repos {
		for _, status := range []string{"queued", "in_progress"} {
			var runs struct {
				WorkflowRuns []struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"workflow_runs"`
			}
			if err := c.get(ctx, "/repos/"+repo+"/actions/runs?per_page=50&status="+status, &runs); err != nil {
				return nil, err
			}
			for _, run := range runs.WorkflowRuns {
				var jobs struct {
					Jobs []struct {
						ID        int64     `json:"id"`
						Name      string    `json:"name"`
						Status    string    `json:"status"`
						Labels    []string  `json:"labels"`
						CreatedAt time.Time `json:"created_at"`
						HTMLURL   string    `json:"html_url"`
					} `json:"jobs"`
				}
				if err := c.get(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100", repo, run.ID), &jobs); err != nil {
					return nil, err
				}
				for _, j := range jobs.Jobs {
					if j.Status != "queued" || len(j.Labels) == 0 || !allIn(j.Labels, have) {
						continue
					}
					out = append(out, QueuedJob{ID: j.ID, Repo: repo, Workflow: run.Name, Name: j.Name,
						Labels: j.Labels, Created: j.CreatedAt, URL: j.HTMLURL})
				}
			}
		}
	}
	return out, nil
}

func allIn(labels []string, have map[string]bool) bool {
	for _, l := range labels {
		if !have[strings.ToLower(l)] {
			return false
		}
	}
	return true
}

func (c *Client) repos(ctx context.Context) ([]string, error) {
	if c.repo != "" {
		return []string{c.owner + "/" + c.repo}, nil
	}
	var all []string
	for page := 1; ; page++ {
		var res struct {
			Repositories []struct {
				FullName string `json:"full_name"`
				Archived bool   `json:"archived"`
				Owner    struct {
					Login string `json:"login"`
				} `json:"owner"`
			} `json:"repositories"`
		}
		if err := c.get(ctx, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), &res); err != nil {
			return nil, err
		}
		for _, r := range res.Repositories {
			if !r.Archived && strings.EqualFold(r.Owner.Login, c.owner) {
				all = append(all, r.FullName)
			}
		}
		if len(res.Repositories) < 100 {
			return all, nil
		}
	}
}

func (c *Client) get(ctx context.Context, path string, into any) error {
	tok, err := c.installationToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.api+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return c.do(req, http.StatusOK, into)
}

// installationToken returns a cached installation access token, refreshing it 5 minutes early.
func (c *Client) installationToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Until(c.expires) > 5*time.Minute {
		return c.token, nil
	}
	now := time.Now()
	appJWT, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    c.appID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}).SignedString(c.key)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/app/installations/%d/access_tokens", c.api, c.installationID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+appJWT)
	req.Header.Set("Accept", "application/vnd.github+json")
	var res struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := c.do(req, http.StatusCreated, &res); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	c.token, c.expires = res.Token, res.ExpiresAt
	return c.token, nil
}

var tokenPattern = regexp.MustCompile(`gh[a-z]_[A-Za-z0-9_]+`)

// Calls is the number of API requests made so far.
func (c *Client) Calls() int64 { return c.calls.Load() }

func (c *Client) do(req *http.Request, want int, into any) error {
	c.calls.Add(1)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != want {
		msg := tokenPattern.ReplaceAllString(strings.TrimSpace(string(body)), "[redacted]")
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("%s %s: %s: %s", req.Method, req.URL.Path, resp.Status, msg)
	}
	return json.Unmarshal(body, into)
}

// LatestRunnerVersion returns the newest actions/runner release version, without the leading "v".
func (c *Client) LatestRunnerVersion(ctx context.Context) (string, error) {
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := c.get(ctx, "/repos/actions/runner/releases/latest", &rel); err != nil {
		return "", err
	}
	return strings.TrimPrefix(rel.TagName, "v"), nil
}
