package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"syscall"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/github"
)

// Safeguards shown on the status page.
type Safeguards struct {
	DiskFree    int64              // bytes free on the filesystem holding Docker's data (-1 = unknown)
	MinFreeDisk int64              // runners don't start below this
	DiskLow     bool               // true while below MinFreeDisk
	Queued      []github.QueuedJob // matching jobs waiting for a runner (from the last check)
	StuckAfter  time.Duration      // a queued job older than this is "stuck"
	Stuck       int                // how many of Queued are stuck
	CheckedAt   time.Time
	CheckError  string
}

// updateDisk refreshes the free-disk figure and raises or clears the low-disk state.
func (c *Controller) updateDisk() {
	free := int64(-1)
	var st syscall.Statfs_t
	if err := syscall.Statfs(c.cfg.DiskPath, &st); err == nil {
		free = int64(st.Bavail) * int64(st.Bsize)
	}
	c.mu.Lock()
	wasLow := c.safe.DiskLow
	c.safe.DiskFree, c.safe.MinFreeDisk = free, c.cfg.MinFreeDisk
	c.safe.DiskLow = free >= 0 && free < c.cfg.MinFreeDisk
	nowLow := c.safe.DiskLow
	c.mu.Unlock()
	switch {
	case nowLow && !wasLow:
		c.alert(fmt.Sprintf("disk low: %s free, below the %s minimum; no new runners start until space is freed (jobs wait in the queue)",
			gib(free), gib(c.cfg.MinFreeDisk)))
	case !nowLow && wasLow:
		c.alert(fmt.Sprintf("disk ok again: %s free; runners start again", gib(free)))
	}
}

// diskLow reports whether new runners must not start.
func (c *Controller) diskLow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.safe.DiskLow
}

// watchQueue periodically lists queued jobs that match the scale set's labels and alerts once per
// job that has waited longer than StuckAfter: the scale set should be taking these, so a stuck job
// means the runners are at capacity for a long time, the disk guard is active, or labels don't match.
func (c *Controller) watchQueue(ctx context.Context) {
	if c.rest == nil {
		return
	}
	alerted := map[int64]bool{}
	t := time.NewTicker(c.cfg.CheckEvery)
	defer t.Stop()
	for {
		jobs, err := c.rest.QueuedJobs(ctx, c.cfg.Labels)
		if ctx.Err() != nil {
			return
		}
		stuck := 0
		seen := map[int64]bool{}
		for _, j := range jobs {
			seen[j.ID] = true
			if time.Since(j.Created) < c.cfg.StuckAfter {
				continue
			}
			stuck++
			if !alerted[j.ID] {
				alerted[j.ID] = true
				c.alert(fmt.Sprintf("job waiting %s for a runner: %s · %s · %s %s",
					time.Since(j.Created).Round(time.Minute), j.Repo, j.Workflow, j.Name, j.URL))
			}
		}
		for id := range alerted {
			if !seen[id] {
				delete(alerted, id)
			}
		}
		c.mu.Lock()
		c.safe.Queued, c.safe.Stuck, c.safe.StuckAfter, c.safe.CheckedAt = jobs, stuck, c.cfg.StuckAfter, time.Now()
		c.safe.CheckError = ""
		if err != nil {
			c.safe.CheckError = err.Error()
		}
		c.mu.Unlock()
		if err != nil {
			c.log.Warn("queued-job check failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// alert logs a warning and, if configured, posts it to the webhook (Slack- and Discord-compatible).
func (c *Controller) alert(msg string) {
	c.log.Warn("ALERT " + msg)
	if c.cfg.AlertWebhook == "" {
		return
	}
	text := "gha-runners: " + msg
	body, _ := json.Marshal(map[string]string{"text": text, "content": text})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.AlertWebhook, bytes.NewReader(body))
		if err != nil {
			c.log.Error("alert webhook", "error", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			c.log.Error("alert webhook", "error", err)
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			c.log.Error("alert webhook", "status", resp.Status)
		}
	}()
}

func gib(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }
