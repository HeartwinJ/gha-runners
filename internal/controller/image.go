package controller

import (
	"context"
	"time"
)

// Waits between attempts to replace a missing runner image that has no working fallback yet.
const (
	recoverRetryMin = time.Minute
	recoverRetryMax = 30 * time.Minute
)

// keepActive makes sure a stopped container holds the active image, so `docker image prune -a`
// doesn't delete it while no runner uses it.
func (c *Controller) keepActive(ctx context.Context) {
	c.keepMu.Lock() // the image may switch meanwhile; the last call must see the newest one
	defer c.keepMu.Unlock()
	img := c.activeImage()
	if err := c.docker.KeepImage(ctx, img); err != nil && ctx.Err() == nil {
		c.log.Warn("protect the runner image from pruning; will retry", "image", img, "error", err)
	}
}

// imageMissingLocked reports whether the active image is known to be gone. Caller holds c.mu.
func (c *Controller) imageMissingLocked() bool {
	return c.missingImage != "" && c.missingImage == c.image
}

// checkImage looks whether the active image still exists. While it doesn't, no runners start and
// imageLoop replaces it. It alerts once, when the image is first found missing.
func (c *Controller) checkImage(ctx context.Context) (img string, missing bool) {
	img = c.activeImage()
	missing = c.docker.ImageMissing(ctx, img)
	c.mu.Lock()
	was := c.missingImage == img
	switch {
	case missing:
		c.missingImage = img
	case was:
		c.missingImage = ""
	}
	if missing != was {
		c.touchLocked()
	}
	c.mu.Unlock()
	if missing && !was {
		c.alert("error", "runner image "+img+" is gone from the host (deleted by an image prune?); no new runners start until it is replaced")
		select {
		case c.imageCheck <- struct{}{}:
		default:
		}
	} else if !missing && was {
		c.alert("info", "runner image "+img+" is back; runners start again")
	}
	return img, missing
}

// imageLoop keeps the active image protected and replaces it if it disappears anyway.
func (c *Controller) imageLoop(ctx context.Context) {
	t := time.NewTicker(c.cfg.ReapEvery)
	defer t.Stop()
	var next time.Time
	wait := recoverRetryMin
	for {
		if img, missing := c.checkImage(ctx); !missing {
			c.keepActive(ctx)
			next, wait = time.Time{}, recoverRetryMin
		} else if !time.Now().Before(next) && !c.recoverImage(ctx, img) {
			next = time.Now().Add(wait)
			wait = min(wait*2, recoverRetryMax)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.imageCheck:
		}
	}
}

// recoverImage switches from a missing image to the configured one if that exists and passes its
// self-test, and asks for a rebuild either way. It reports whether runners can start again.
func (c *Controller) recoverImage(ctx context.Context, gone string) bool {
	fallback, problem := c.cfg.Image, ""
	if fallback == gone || c.docker.ImageMissing(ctx, fallback) {
		problem = "there is no other image to fall back to"
	} else if p := c.selfTest(ctx, fallback); p != "" {
		problem = "self-test of the fallback " + fallback + ": " + p
	}
	if ctx.Err() != nil {
		return false
	}
	if problem == "" {
		ver, _ := c.docker.ImageRunnerVersion(ctx, fallback)
		c.mu.Lock()
		switched := c.image == gone // an update may have switched to a new image meanwhile
		if switched {
			c.image, c.status.Image, c.update.RunnerVersion = fallback, fallback, ver
			c.touchLocked()
		}
		c.mu.Unlock()
		if !switched {
			return true
		}
		c.keepActive(ctx)
		c.alert("info", "runners now use "+fallback+" (self-test passed) because "+gone+" is gone")
	}
	next := "rebuilding the image"
	if !c.cfg.AutoUpdate {
		next = "auto-update is off: redeploy the stack with a build to get a new image"
	}
	if problem != "" {
		c.log.Error("replace the missing runner image; will retry", "problem", problem, "next", next)
		c.event(Event{Level: "error", Text: "runner image " + gone + " is gone and " + problem + "; " + next})
	}
	c.requestRebuild("the runner image was gone")
	return problem == ""
}
