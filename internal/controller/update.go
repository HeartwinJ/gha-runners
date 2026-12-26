package controller

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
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
		c.removeOldImages(ctx)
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
	return c.requestRebuild("requested from the web UI")
}

func (c *Controller) requestRebuild(why string) bool {
	if !c.cfg.AutoUpdate {
		return false
	}
	select {
	case c.rebuildNow <- struct{}{}:
		c.mu.Lock()
		c.update.Pending = len(c.rebuildNow) > 0 // the update loop may already have taken it
		c.touchLocked()
		c.mu.Unlock()
		c.info("runner image rebuild pending: " + why)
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
	// Never go back to an older version than the runners have (a newer one may be configured).
	target := latest
	if newerOrEqual(current, latest) {
		target = current
	}
	old := c.activeImage()
	// A unique tag per build: never retag the image running runners use.
	tag := imageRepo(old) + ":" + target + "-" + time.Now().UTC().Format("20060102-1504")
	if target == current {
		c.alert("info", "rebuilding the runner image for OS package updates: "+tag)
	} else {
		c.alert("info", "actions/runner "+latest+" released (runners have "+orUnknown(current)+"); building "+tag)
	}
	c.setStage("building " + tag)
	if out, err := c.docker.BuildRunnerImage(ctx, target, tag); err != nil {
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
	if err := writeFile(filepath.Join(c.cfg.StateDir, activeImageFile), []byte(tag+"\n")); err != nil {
		c.log.Warn("remember active image", "error", err)
	}
	c.mu.Lock()
	c.image = tag
	c.status.Image = tag
	c.status.SelfTest = run
	c.update.RunnerVersion = target
	c.mu.Unlock()
	c.finishUpdate("updated to "+target, nil, false)
	c.alert("info", "runners now use "+tag+" (actions/runner "+target+", self-test passed)")
	c.keepActive(ctx) // before the cleanup: it releases the old image
	c.removeOldImages(ctx)
}

// autoBuiltTag matches the tags checkUpdate gives its images (<version>-<date>-<time>).
var autoBuiltTag = regexp.MustCompile(`^[0-9]+(\.[0-9]+)+-[0-9]{8}-[0-9]{4}$`)

// oldImages picks the images earlier updates built that are no longer the active one. It never
// picks the configured image or a tag the controller didn't make.
func oldImages(refs []string, configured, active string) []string {
	var out []string
	for _, ref := range refs {
		repo := imageRepo(ref)
		if ref == configured || ref == active || repo != imageRepo(configured) ||
			!autoBuiltTag.MatchString(strings.TrimPrefix(ref[len(repo):], ":")) {
			continue
		}
		out = append(out, ref)
	}
	return out
}

// removeOldImages drops superseded auto-built images (several GB each). Docker refuses while a
// runner still uses one, so this runs again at every update check.
func (c *Controller) removeOldImages(ctx context.Context) {
	refs, err := c.docker.RunnerImages(ctx)
	if err != nil {
		c.log.Warn("list runner images", "error", err)
		return
	}
	for _, ref := range oldImages(refs, c.cfg.Image, c.activeImage()) {
		if err := c.docker.RemoveImage(ctx, ref); err != nil {
			c.log.Info("old runner image not removed yet", "image", ref, "error", err)
			continue
		}
		c.log.Info("removed old runner image", "image", ref)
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
