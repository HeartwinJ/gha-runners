package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/github"
)

// Safeguards shown on the status page.
type Safeguards struct {
	DiskFree    int64              // bytes free on the filesystem holding Docker's data (-1 = unknown)
	MinFreeDisk int64              // runners don't start below this
	DiskLow     bool               // true while below MinFreeDisk
	DiskAt      time.Time          // when DiskFree was measured
	Queued      []github.QueuedJob // matching jobs waiting for a runner (from the last check)
	StuckAfter  time.Duration      // a queued job older than this is "stuck"
	Stuck       int                // how many of Queued are stuck
	CheckedAt   time.Time          // when Queued was listed (the last successful check)
	CheckError  string             // the last check failed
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
	c.safe.DiskAt = time.Now()
	nowLow := c.safe.DiskLow
	c.touchLocked()
	c.mu.Unlock()
	switch {
	case nowLow && !wasLow:
		c.alert("error", fmt.Sprintf("disk low: %s free, below the %s minimum; no new runners start until space is freed (jobs wait in the queue)",
			gib(free), gib(c.cfg.MinFreeDisk)))
	case !nowLow && wasLow:
		c.alert("info", fmt.Sprintf("disk ok again: %s free; runners start again", gib(free)))
	}
}

// diskEvery is how often free disk space is measured (cheap: one statfs).
const diskEvery = 15 * time.Second

func (c *Controller) diskLoop(ctx context.Context) {
	t := time.NewTicker(diskEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.updateDisk()
		}
	}
}

// queueRecheckMin limits early queue checks (each costs a few GitHub API calls per repository).
const queueRecheckMin = 30 * time.Second

// queueCallsPerHour caps what queue checks use of GitHub's API limit (at least 5000 calls an hour).
const queueCallsPerHour = 2000

// queueCheckPause is the least time between two queue checks when one takes this many API calls.
func queueCheckPause(calls int64) time.Duration {
	return max(queueRecheckMin, time.Duration(calls)*time.Hour/queueCallsPerHour)
}

// requestQueueCheck asks watchQueue to look at the queue soon (a job appeared, started or finished).
func (c *Controller) requestQueueCheck() {
	select {
	case c.queueRecheck <- struct{}{}:
	default:
	}
}

// diskLow reports whether new runners must not start.
func (c *Controller) diskLow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.safe.DiskLow
}

// busySummaryEvery limits the "all runners busy" summary alert.
const busySummaryEvery = time.Hour

// slotFreeGrace is how long a runner slot must have been free before a waiting job counts as stuck.
// Between one runner finishing and the next one starting, a slot is free for a few seconds; a check
// that lands in that gap must not report the jobs queued behind the busy runners.
const slotFreeGrace = 2 * time.Minute

// slotFreeLongEnough reports whether a runner slot has been free for at least slotFreeGrace:
// below capacity now, and no runner has finished or been removed within the grace period.
func slotFreeLongEnough(atCapacity bool, slotFreed, now time.Time) bool {
	return !atCapacity && now.Sub(slotFreed) >= slotFreeGrace
}

// watchQueue periodically lists queued jobs that match the scale set's labels. A job waiting longer
// than StuckAfter while a runner slot has been free for slotFreeGrace means something is wrong (labels, disk guard, controller,
// GitHub): alert once per job. When all runners are busy, waiting is expected; send at most one
// capacity summary per hour instead, so a busy day doesn't produce an alert per job.
func (c *Controller) watchQueue(ctx context.Context) {
	if c.rest == nil {
		return
	}
	alerted := map[int64]bool{}
	var lastBusySummary time.Time
	t := time.NewTicker(c.cfg.CheckEvery)
	defer t.Stop()
	for {
		callsBefore := c.rest.Calls()
		jobs, err := c.rest.QueuedJobs(ctx, c.cfg.Labels)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		maxRunners := c.maxRunnersLocked()
		atCapacity := maxRunners > 0 && c.activeRunnersLocked() >= maxRunners
		paused := c.settings.Paused
		slotFree := slotFreeLongEnough(atCapacity, c.slotFreed, time.Now())
		c.mu.Unlock()
		stuck := 0
		var longest time.Duration
		seen := map[int64]bool{}
		for _, j := range jobs {
			seen[j.ID] = true
			waited := time.Since(j.Created)
			longest = max(longest, waited)
			if waited < c.cfg.StuckAfter {
				continue
			}
			stuck++
			if slotFree && !paused && !alerted[j.ID] {
				alerted[j.ID] = true
				c.alert("warn", fmt.Sprintf("job waiting %s for a runner although a runner slot is free: %s · %s · %s %s",
					waited.Round(time.Minute), j.Repo, j.Workflow, j.Name, j.URL))
			}
		}
		if stuck > 0 && atCapacity && time.Since(lastBusySummary) >= busySummaryEvery {
			lastBusySummary = time.Now()
			c.alert("warn", fmt.Sprintf("capacity: %d job(s) waiting, the longest for %s; all %d runners busy",
				len(jobs), longest.Round(time.Minute), maxRunners))
		}
		for id := range alerted { // forget jobs that left the queue; a failed check says nothing about them
			if err == nil && !seen[id] {
				delete(alerted, id)
			}
		}
		c.mu.Lock()
		hadError := c.safe.CheckError != ""
		if err == nil { // on failure, keep the last list; CheckedAt says how old it is
			c.safe.Queued, c.safe.Stuck, c.safe.CheckedAt = jobs, stuck, time.Now()
		}
		c.safe.StuckAfter = c.cfg.StuckAfter
		c.safe.CheckError = ""
		if err != nil {
			c.safe.CheckError = err.Error()
		}
		c.touchLocked()
		c.mu.Unlock()
		if err != nil {
			c.log.Warn("queued-job check failed", "error", err)
			if !hadError {
				c.warn("checking GitHub's job queue failed (the waiting list may be out of date): " + err.Error())
			}
		} else if hadError {
			c.info("checking GitHub's job queue works again")
		}
		checked, pause := time.Now(), queueCheckPause(c.rest.Calls()-callsBefore)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.queueRecheck:
		}
		if d := pause - time.Since(checked); d > 0 && !sleep(ctx, d) {
			return
		}
	}
}

// alert logs a warning, adds it to the activity log at level (info, warn, error) and, if
// configured, posts it to the webhook (Slack- and Discord-compatible).
func (c *Controller) alert(level, msg string) {
	c.log.Warn("ALERT " + msg)
	c.event(Event{Level: level, Text: msg})
	if c.cfg.AlertWebhook == "" {
		return
	}
	text := "gha-runners: " + msg
	if r := []rune(text); len(r) > maxAlertText {
		text = string(r[:maxAlertText]) + "…"
	}
	body, _ := json.Marshal(map[string]string{"text": text, "content": text})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.AlertWebhook, bytes.NewReader(body))
		if err != nil {
			c.log.Error("alert webhook", "error", withoutURL(err))
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			c.log.Error("alert webhook", "error", withoutURL(err))
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			c.log.Error("alert webhook", "status", resp.Status)
		}
	}()
}

// maxAlertText keeps alerts under Discord's 2000-character limit (longer messages are refused).
const maxAlertText = 1900

// withoutURL strips the URL from an HTTP client error: a webhook's URL is its secret.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func gib(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }
