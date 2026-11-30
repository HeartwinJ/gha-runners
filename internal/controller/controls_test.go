package controller

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/config"
)

func testController(t *testing.T) *Controller {
	t.Helper()
	return &Controller{
		cfg:     &config.Config{MaxRunners: 2, StateDir: t.TempDir(), GitHubURL: "https://github.com/acme"},
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		runners: map[string]*Runner{},
	}
}

func TestControlsPersist(t *testing.T) {
	c := testController(t)
	if got := c.maxRunnersLocked(); got != 2 {
		t.Fatalf("default max = %d", got)
	}
	if err := c.SetMaxRunners(3); err != nil {
		t.Fatal(err)
	}
	if err := c.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	if got := c.maxRunnersLocked(); got != 0 {
		t.Fatalf("paused max = %d, want 0", got)
	}
	if err := c.SetMaxRunners(MaxRunnersLimit + 1); err == nil {
		t.Fatal("want error above the limit")
	}
	// A new controller on the same state directory picks the settings up.
	c2 := testController(t)
	c2.cfg.StateDir = c.cfg.StateDir
	c2.loadSettings()
	if !c2.settings.Paused || c2.settings.MaxRunners != 3 {
		t.Fatalf("settings not restored: %+v", c2.settings)
	}
	_ = c2.SetPaused(false)
	if got := c2.maxRunnersLocked(); got != 3 {
		t.Fatalf("resumed max = %d, want 3", got)
	}
}

func TestHistoryPersists(t *testing.T) {
	c := testController(t)
	for i := range 3 {
		c.recordJob(Job{Name: string(rune('a' + i)), Finished: time.Unix(int64(i), 0)})
	}
	c2 := testController(t)
	c2.cfg.StateDir = c.cfg.StateDir
	c2.loadHistory()
	if len(c2.jobs) != 3 || c2.jobs[0].Name != "c" || c2.jobs[2].Name != "a" {
		t.Fatalf("history not restored newest-first: %+v", c2.jobs)
	}
}

func TestJobURL(t *testing.T) {
	c := testController(t)
	if got := c.jobURL("acme", "app", 42); got != "https://github.com/acme/app/actions/runs/42" {
		t.Fatalf("jobURL = %q", got)
	}
	c.cfg.GitHubURL = "https://ghe.example.com/acme"
	if got := c.jobURL("acme", "app", 1); got != "https://ghe.example.com/acme/app/actions/runs/1" {
		t.Fatalf("GHES jobURL = %q", got)
	}
}
