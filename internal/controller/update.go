package controller

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// UpdateStatus is shown on the status page.
type UpdateStatus struct {
	Enabled       bool
	RunnerVersion string // actions/runner version of the active image
	Latest        string // newest release seen at the last check
	CheckedAt     time.Time
	Result        string       // outcome of the last check or update
	Pending       bool         // a rebuild was requested and has not started yet
	Stage         string       // what the update loop is doing now ("" = idle)
	StageSince    time.Time    //
	Failure       string       // the last rebuild failed (cleared by a successful one)
	FailureAt     time.Time    //
	FailedTest    *SelfTestRun // the failed self-test of that rebuild, if it got that far
}

const activeImageFile = "active-image"

// loadActiveImage picks the image runners start from: the one a previous update switched to (kept
// in the state volume) if it still exists and is not older than the configured image, else the
// configured image.
func (c *Controller) loadActiveImage(ctx context.Context) {
	img := c.cfg.Image
	b, err := os.ReadFile(filepath.Join(c.cfg.StateDir, activeImageFile))
	if saved := strings.TrimSpace(string(b)); err == nil && saved != "" && saved != img {
		savedVer, ok := c.docker.ImageRunnerVersion(ctx, saved)
		cfgVer, _ := c.docker.ImageRunnerVersion(ctx, img)
		savedAt, _ := c.docker.ImageCreated(ctx, saved)
		cfgAt, _ := c.docker.ImageCreated(ctx, img)
		// Newer runner version wins; for the same version, the more recently built image.
		if ok && (!newerOrEqual(cfgVer, savedVer) || (savedVer == cfgVer && savedAt.After(cfgAt))) {
			img = saved
		}
	}
	ver, _ := c.docker.ImageRunnerVersion(ctx, img)
	c.mu.Lock()
	c.image = img
	c.status.Image = img
	c.update.Enabled, c.update.RunnerVersion = c.cfg.AutoUpdate, ver
	c.touchLocked()
	c.mu.Unlock()
}

func (c *Controller) activeImage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.image
}

// updateLoop rebuilds the runner image when actions/runner publishes a new release (GitHub stops
// assigning jobs to runners that fall too far behind), self-tests it, and switches runners to it only
// if the self-test passes. Running runners keep their image; new runners use the new one.
func (c *Controller) updateLoop(ctx context.Context) {
	if !c.cfg.AutoUpdate || c.rest == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(time.Minute):
	}
	t := time.NewTicker(c.cfg.UpdateEvery)
	defer t.Stop()
	for {
		// A new release, or the active image is older than RebuildEvery (OS package updates).
		force := false
		if created, ok := c.docker.ImageCreated(ctx, c.activeImage()); ok && time.Since(created) > c.cfg.RebuildEvery {
			force = true
		}
		c.checkUpdate(ctx, force)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.rebuildNow:
			c.mu.Lock()
			c.update.Pending = false
			c.mu.Unlock()
			c.checkUpdate(ctx, true)
		}
	}
}

// RequestRebuild asks the update loop to rebuild and self-test the runner image now. It reports
// false if auto-update is off or a rebuild is already pending.
func (c *Controller) RequestRebuild() bool {
	if !c.cfg.AutoUpdate {
		return false
	}
	select {
	case c.rebuildNow <- struct{}{}:
		c.mu.Lock()
		c.update.Pending = len(c.rebuildNow) > 0 // the update loop may already have taken it
		c.touchLocked()
		c.mu.Unlock()
		c.info("runner image rebuild requested from the web UI")
		return true
	default:
		return false
	}
}

func (c *Controller) checkUpdate(ctx context.Context, force bool) {
	c.setStage("checking for a new actions/runner release")
	latest, err := c.rest.LatestRunnerVersion(ctx)
	c.mu.Lock()
	c.update.CheckedAt = time.Now()
	current := c.update.RunnerVersion
	if err != nil {
		c.update.Result = "release check failed: " + err.Error()
	} else {
		c.update.Latest = latest
		c.update.Result = "up to date"
	}
	c.update.Stage, c.update.StageSince = "", time.Time{}
	c.touchLocked()
	c.mu.Unlock()
	if err != nil {
		c.log.Warn("runner release check failed", "error", err)
		c.warn("checking for a new actions/runner release failed: " + err.Error())
		return
	}
	if !force && current != "" && newerOrEqual(current, latest) {
		return
	}
	old := c.activeImage()
	// A unique tag per build: never retag the image running runners use.
	tag := imageRepo(old) + ":" + latest + "-" + time.Now().UTC().Format("20060102-1504")
	if force && newerOrEqual(current, latest) {
		c.alert("info", "rebuilding the runner image for OS package updates: "+tag)
	} else {
		c.alert("info", "actions/runner "+latest+" released (runners have "+orUnknown(current)+"); building "+tag)
	}
	c.setStage("building " + tag)
	if out, err := c.docker.BuildRunnerImage(ctx, latest, tag); err != nil {
		c.log.Error("runner image build", "output", lastLines(out, 30))
		c.alert("error", "runner image "+tag+" failed to build; runners stay on "+old+": "+err.Error())
		c.finishUpdate("build of "+tag+" failed: "+err.Error(), nil, true)
		return
	}
	c.setStage("self-testing " + tag)
	res, err := c.docker.SelfTest(ctx, tag)
	run := &SelfTestRun{Image: tag, At: time.Now(), SelfTestResult: res}
	if err != nil || res.Failures != 0 {
		msg := "self-test failed"
		if err != nil {
			run.Error = err.Error()
			msg += ": " + err.Error()
		} else {
			msg += ": " + strconv.Itoa(res.Failures) + " failure(s)"
		}
		c.alert("error", "runner image "+tag+" "+msg+"; runners stay on "+old)
		c.finishUpdate(tag+" "+msg, run, true)
		_ = c.docker.RemoveImage(context.WithoutCancel(ctx), tag)
		return
	}
	if err := os.WriteFile(filepath.Join(c.cfg.StateDir, activeImageFile), []byte(tag+"\n"), 0o644); err != nil {
		c.log.Warn("remember active image", "error", err)
	}
	c.mu.Lock()
	c.image = tag
	c.status.Image = tag
	c.status.SelfTest = run
	c.update.RunnerVersion = latest
	c.mu.Unlock()
	c.finishUpdate("updated to "+latest, nil, false)
	c.alert("info", "runners now use "+tag+" (actions/runner "+latest+", self-test passed)")
	// Drop the previous auto-built image (never the configured one); fails harmlessly while in use.
	if old != c.cfg.Image && old != tag {
		if err := c.docker.RemoveImage(context.WithoutCancel(ctx), old); err != nil {
			c.log.Info("previous runner image not removed", "image", old, "error", err)
		}
	}
}

// setStage records what the update loop is doing now.
func (c *Controller) setStage(s string) {
	c.mu.Lock()
	c.update.Stage, c.update.StageSince = s, time.Now()
	c.touchLocked()
	c.mu.Unlock()
}

// finishUpdate records the outcome of a rebuild. A failure is kept (with its self-test, if any)
// until a later rebuild succeeds.
func (c *Controller) finishUpdate(result string, failedTest *SelfTestRun, failed bool) {
	c.mu.Lock()
	c.update.Result = result
	c.update.Stage, c.update.StageSince = "", time.Time{}
	if failed {
		c.update.Failure, c.update.FailureAt, c.update.FailedTest = result, time.Now(), failedTest
	} else {
		c.update.Failure, c.update.FailureAt, c.update.FailedTest = "", time.Time{}, nil
	}
	c.touchLocked()
	c.mu.Unlock()
}

// newerOrEqual reports whether version a >= b (dotted numbers; unknown "" counts as oldest).
func newerOrEqual(a, b string) bool {
	if b == "" {
		return true
	}
	if a == "" {
		return false
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x > y
		}
	}
	return true
}

// imageRepo strips the tag from an image reference ("localhost/gha-runner:dev" -> "localhost/gha-runner").
func imageRepo(ref string) string {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i]
	}
	return ref
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown version"
	}
	return s
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
