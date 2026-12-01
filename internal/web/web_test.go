package web

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/config"
	"github.com/HeartwinJ/gha-runners/internal/controller"
	"github.com/HeartwinJ/gha-runners/internal/github"
	"github.com/HeartwinJ/gha-runners/internal/runners"
)

const testPassword = "correct horse battery"

func newTestServer(t *testing.T) (*httptest.Server, *controller.Controller) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
	cfg := &config.Config{GitHubURL: "https://github.com/acme", AppClientID: "Iv23test", AppInstallationID: 1,
		AppPrivateKey: pemKey, ScaleSetName: "gha-runners", MaxRunners: 2, StateDir: t.TempDir(), UIPassword: testPassword}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := controller.New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Handler(c, testPassword, log))
	t.Cleanup(srv.Close)
	return srv, c
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func post(t *testing.T, srv *httptest.Server, path string, form url.Values, cookie *http.Cookie, origin bool) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin {
		req.Header.Set("Origin", srv.URL)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func login(t *testing.T, srv *httptest.Server) *http.Cookie {
	t.Helper()
	resp := post(t, srv, "/login", url.Values{"password": {testPassword}}, nil, true)
	for _, ck := range resp.Cookies() {
		if ck.Name == cookieName {
			return ck
		}
	}
	t.Fatalf("login set no session cookie (status %d)", resp.StatusCode)
	return nil
}

func TestPagesNeedLogin(t *testing.T) {
	srv, _ := newTestServer(t)
	resp, err := noRedirect().Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("GET / without session: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp := post(t, srv, "/login", url.Values{"password": {"wrong"}}, nil, true); !strings.Contains(resp.Header.Get("Location"), "error") {
		t.Fatalf("wrong password not rejected: %s", resp.Header.Get("Location"))
	}
	if resp := post(t, srv, "/login", url.Values{"password": {testPassword}}, nil, false); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site login not refused: %d", resp.StatusCode)
	}
}

func TestLoginRateLimit(t *testing.T) {
	srv, _ := newTestServer(t)
	for range maxFailures {
		post(t, srv, "/login", url.Values{"password": {"wrong"}}, nil, true)
	}
	resp := post(t, srv, "/login", url.Values{"password": {testPassword}}, nil, true)
	if !strings.Contains(resp.Header.Get("Location"), "Too+many") {
		t.Fatalf("correct password accepted during lockout: %s", resp.Header.Get("Location"))
	}
}

func TestDashboardAndControls(t *testing.T) {
	srv, c := newTestServer(t)
	ck := login(t, srv)
	for _, path := range []string{"/", "/history", "/software", "/runners/nope/logs"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.AddCookie(ck)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Sign out") {
			t.Fatalf("GET %s: %d", path, resp.StatusCode)
		}
	}
	// Live refresh after the session is gone: htmx is sent to the login page instead of a redirect body.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	req.Header.Set("HX-Request", "true")
	if resp, err := noRedirect().Do(req); err != nil || resp.Header.Get("HX-Redirect") != "/login" {
		t.Fatalf("htmx request without session: %v %v", err, resp.Header)
	}
	// Static assets need no session and versioned URLs are cached.
	resp, err := http.Get(srv.URL + assetURL("app.css"))
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("static asset: %v %v", err, resp)
	}
	resp.Body.Close()
	if resp := post(t, srv, "/control/pause", nil, ck, false); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("control without origin not refused: %d", resp.StatusCode)
	}
	post(t, srv, "/control/pause", nil, ck, true)
	if !c.Snapshot().Paused {
		t.Fatal("pause did not take effect")
	}
	post(t, srv, "/control/max", url.Values{"max": {"3"}}, ck, true)
	post(t, srv, "/control/resume", nil, ck, true)
	if s := c.Snapshot(); s.Paused || s.MaxRunners != 3 {
		t.Fatalf("resume/max: paused=%v max=%d", s.Paused, s.MaxRunners)
	}
}

func TestAPIBasicAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/status", nil)
	req.SetBasicAuth("x", testPassword)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("api status: %v %v", err, resp.StatusCode)
	}
	resp.Body.Close()
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/api/rebuild", nil)
	req.SetBasicAuth("x", testPassword)
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rebuild without X-GHA-Runners: %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestTemplatesRender(t *testing.T) {
	now := time.Now()
	s := controller.Status{
		Phase: "running", ScaleSet: "gha-runners", ScaleSetID: 1, Labels: []string{"self-hosted", "ARM64"},
		MaxRunners: 2, Image: "img", Since: now, Version: "test",
		SelfTest: &runners.SelfTestResult{Failures: 1, Duration: time.Second, Output: "FAIL <x>"},
		Runners: []controller.Runner{
			{Name: "r1", Started: now, Job: &controller.Job{Repo: "o/r", Workflow: "ci.yml", Name: "build", URL: "https://github.com/o/r/actions/runs/1"}},
			{Name: "r2", Started: now, Finishing: now},
			{Name: "r3", Started: now, Adopted: true},
		},
		Safeguards: controller.Safeguards{DiskFree: 3 << 30, MinFreeDisk: 15 << 30, DiskLow: true, Stuck: 1, StuckAfter: 10 * time.Minute,
			Queued: []github.QueuedJob{{Repo: "o/r", Workflow: "CI", Name: "lint", Created: now.Add(-time.Hour), URL: "https://example.com/j"}}},
		Update: controller.UpdateStatus{Enabled: true, RunnerVersion: "2.338.2", Latest: "2.339.0", Result: "building x", CheckedAt: now},
		Jobs: []controller.Job{
			{Repo: "o/r", Name: "build", Result: "succeeded", Queued: now.Add(-90 * time.Second), Assigned: now.Add(-80 * time.Second), Finished: now},
			{Repo: "o/r", Name: "test", Result: "failed", Queued: now.Add(-50 * time.Second), Assigned: now.Add(-20 * time.Second), Finished: now},
		},
	}
	var b bytes.Buffer
	if err := pages.ExecuteTemplate(&b, "dashboard", dashboardData(s, "hello", now)); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"r1", "(finishing)", "(adopted)", "disk low", "3.0 GiB", "waiting over 10m", "lint",
		"2.338.2", "building x", "succeeded", "FAIL &lt;x&gt;", "hello", `value="2" selected`, "/runners/r1/logs"} {
		if !strings.Contains(out, want) {
			t.Errorf("dashboard lacks %q", want)
		}
	}
	// 24 h summary: 2 jobs, 1 failed, median pickup (10s, 30s) = 20s, median run (80s, 20s) = 50s.
	for _, want := range []string{"50%", "1 failed", "median pickup <span class=\"font-medium text-base-content\">20s</span>", ">50s<"} {
		if !strings.Contains(out, want) {
			t.Errorf("dashboard summary lacks %q", want)
		}
	}
	for d, want := range map[time.Duration]string{42 * time.Second: "42s", 103 * time.Second: "1m 43s", 2 * time.Hour: "2h",
		3*time.Hour + 12*time.Minute + 5*time.Second: "3h 12m", 50 * time.Hour: "2d 2h"} {
		if got := human(d); got != want {
			t.Errorf("human(%v) = %q, want %q", d, got, want)
		}
	}
	rows := markdownTable("# x\n\n| Tool | Version |\n|---|---|\n| git | 2.5 |\n| gh | 2.1 |\n")
	if len(rows) != 2 || rows[0][0] != "git" || rows[1][1] != "2.1" {
		t.Fatalf("markdownTable: %v", rows)
	}
}
