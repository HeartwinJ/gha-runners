package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/actions/scaleset/listener"
)

// Settings are runtime controls changed from the web UI; they survive restarts (state volume).
type Settings struct {
	Paused     bool `json:"paused"`                // take no new jobs (running jobs finish)
	MaxRunners int  `json:"max_runners,omitempty"` // 0 = GHA_RUNNERS_MAX_RUNNERS
}

// MaxRunnersLimit caps what the UI may set; the host's slice limits still apply.
const MaxRunnersLimit = 10

const (
	settingsFile = "settings.json"
	historyFile  = "jobs.jsonl"
	keepHistory  = 1000
)

func (c *Controller) loadSettings() {
	b, err := os.ReadFile(filepath.Join(c.cfg.StateDir, settingsFile))
	if err != nil {
		return
	}
	var s Settings
	if err := json.Unmarshal(b, &s); err != nil {
		c.log.Warn("ignoring unreadable settings", "error", err)
		return
	}
	c.mu.Lock()
	c.settings = s
	c.mu.Unlock()
}

// maxRunnersLocked is the number of runners the controller may run now. Caller holds c.mu.
func (c *Controller) maxRunnersLocked() int {
	switch {
	case c.settings.Paused:
		return 0
	case c.settings.MaxRunners > 0:
		return c.settings.MaxRunners
	default:
		return c.cfg.MaxRunners
	}
}

// SetPaused stops (or resumes) taking new jobs. Running jobs are not affected.
func (c *Controller) SetPaused(paused bool) error {
	c.mu.Lock()
	c.settings.Paused = paused
	err := c.applySettingsLocked()
	c.mu.Unlock()
	if paused {
		c.log.Info("paused: taking no new jobs")
		c.warn("paused from the web UI: no new jobs are taken; running jobs finish")
	} else {
		c.log.Info("resumed: taking jobs")
		c.info("resumed from the web UI: taking jobs")
	}
	return err
}

// SetMaxRunners changes the runner limit (0 = back to GHA_RUNNERS_MAX_RUNNERS).
func (c *Controller) SetMaxRunners(n int) error {
	if n < 0 || n > MaxRunnersLimit {
		return fmt.Errorf("max runners must be between 1 and %d", MaxRunnersLimit)
	}
	c.mu.Lock()
	c.settings.MaxRunners = n
	err := c.applySettingsLocked()
	limit := c.status.Capacity.Limit
	c.mu.Unlock()
	c.log.Info("max runners changed", "max_runners", n)
	if n == 0 {
		c.info(fmt.Sprintf("max runners reset to the default (%d) from the web UI", limit))
	} else {
		c.info(fmt.Sprintf("max runners set to %d from the web UI", n))
	}
	return err
}

// applySettingsLocked saves the settings and tells the listener the new capacity. Caller holds c.mu.
func (c *Controller) applySettingsLocked() error {
	if c.listener != nil {
		c.listener.SetMaxRunners(c.maxRunnersLocked())
	}
	c.syncSettingsLocked()
	b, _ := json.Marshal(c.settings)
	return writeFile(filepath.Join(c.cfg.StateDir, settingsFile), b)
}

// writeFile replaces a file in one step, so a crash or a full disk can't leave half of it.
func writeFile(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// syncSettingsLocked copies the settings into the status. Caller holds c.mu.
func (c *Controller) syncSettingsLocked() {
	c.status.MaxRunners, c.status.Paused = c.maxRunnersLocked(), c.settings.Paused
	limit := c.cfg.MaxRunners
	if c.settings.MaxRunners > 0 {
		limit = c.settings.MaxRunners
	}
	c.status.Capacity = Capacity{Limit: limit, Default: c.cfg.MaxRunners, Override: c.settings.MaxRunners > 0, Max: MaxRunnersLimit}
	c.touchLocked()
}

func (c *Controller) setListener(l *listener.Listener) {
	c.mu.Lock()
	c.listener = l
	c.mu.Unlock()
}

// loadHistory reads the most recent jobs from the state volume (newest first in memory).
func (c *Controller) loadHistory() {
	f, err := os.Open(filepath.Join(c.cfg.StateDir, historyFile))
	if err != nil {
		return
	}
	defer f.Close()
	var jobs []Job
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var j Job
		if json.Unmarshal(sc.Bytes(), &j) == nil {
			jobs = append(jobs, j)
		}
	}
	if len(jobs) > keepHistory {
		jobs = jobs[len(jobs)-keepHistory:]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range jobs { // oldest first, so sequence numbers grow with time
		c.jobSeq++
		jobs[i].Seq = c.jobSeq
	}
	slices.Reverse(jobs)
	c.jobs = jobs
	c.touchLocked()
}

// recordJobLocked adds a finished job to the history and its file, compacting the file now and
// then. Caller holds c.mu.
func (c *Controller) recordJobLocked(j Job) {
	path := filepath.Join(c.cfg.StateDir, historyFile)
	c.jobSeq++
	j.Seq = c.jobSeq
	c.jobs = append([]Job{j}, c.jobs...)
	if len(c.jobs) > keepHistory {
		c.jobs = c.jobs[:keepHistory]
	}
	c.historyWrites++
	if c.historyWrites%100 == 0 { // rewrite with only the kept jobs
		tmp := path + ".tmp"
		if f, err := os.Create(tmp); err == nil {
			enc := json.NewEncoder(f)
			for i := len(c.jobs) - 1; i >= 0; i-- {
				_ = enc.Encode(c.jobs[i])
			}
			_ = f.Close()
			_ = os.Rename(tmp, path)
			return
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		c.log.Warn("record job history", "error", err)
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(j)
}

// jobURL links a job's workflow run on GitHub.
func (c *Controller) jobURL(owner, repo string, runID int64) string {
	if runID == 0 {
		return ""
	}
	return fmt.Sprintf("%s/%s/%s/actions/runs/%d", c.githubHost(), owner, repo, runID)
}

func (c *Controller) githubHost() string {
	u := c.cfg.GitHubURL
	for i, n := 0, 0; i < len(u); i++ {
		if u[i] == '/' {
			n++
			if n == 3 {
				return u[:i]
			}
		}
	}
	return u
}

// FollowRunnerLogs streams a tracked runner's container output (see runners.Docker.FollowLogs).
func (c *Controller) FollowRunnerLogs(ctx context.Context, name string, tail int) (io.ReadCloser, error) {
	c.mu.Lock()
	r, ok := c.runners[name]
	id := ""
	if ok {
		id = r.ContainerID
	}
	c.mu.Unlock()
	if id == "" {
		return nil, fmt.Errorf("no runner named %s is running (it may have finished; see the job history)", name)
	}
	return c.docker.FollowLogs(ctx, id, tail)
}

// Software returns the active runner image's software list (cached per image).
func (c *Controller) Software(ctx context.Context) (image, list string, err error) {
	image = c.activeImage()
	c.mu.Lock()
	if c.softwareFor == image && c.software != "" {
		defer c.mu.Unlock()
		return image, c.software, nil
	}
	c.mu.Unlock()
	list, err = c.docker.ReadImageFile(ctx, image, "/usr/share/gha-runners/SOFTWARE.md")
	if err != nil {
		return image, "", fmt.Errorf("read software list (images built before it existed don't have one): %w", err)
	}
	c.mu.Lock()
	c.software, c.softwareFor = list, image
	c.mu.Unlock()
	return image, list, nil
}
