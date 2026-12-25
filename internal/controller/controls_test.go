package controller

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/config"
	"github.com/actions/scaleset"
)

func testController(t *testing.T) *Controller {
	t.Helper()
	return &Controller{
		cfg:      &config.Config{MaxRunners: 2, StateDir: t.TempDir(), GitHubURL: "https://github.com/acme"},
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		runners:  map[string]*Runner{},
		queuedAt: map[string]queuedTime{},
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

// A runner that can't be started must not fail the message, or GitHub delivers it again and its
// completed jobs are recorded twice.
func TestScaleSurvivesStartFailure(t *testing.T) {
	c := testController(t)
	c.cfg.ScaleSetName = "gha-runners"
	gh, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL: "https://127.0.0.1:1/acme", PersonalAccessToken: "x",
	}, scaleset.WithRetry(scaleset.RetryConfig{
		ShouldRetry: func(context.Context, *http.Response, error) (bool, error) { return false, nil },
	}))
	if err != nil {
		t.Fatal(err)
	}
	c.gh = gh
	msg := &scaleset.RunnerScaleSetMessage{
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "gone", Result: "succeeded"}},
	}
	if err := (&scaler{c: c}).Scale(context.Background(), msg); err != nil {
		t.Fatalf("Scale failed the message: %v", err)
	}
	if len(c.jobs) != 1 || len(c.runners) != 0 {
		t.Fatalf("jobs %d, runners %d; want 1 and 0", len(c.jobs), len(c.runners))
	}
	if c.events[0].Level != "error" {
		t.Fatalf("the failure is not in the activity log: %+v", c.events[0])
	}
}

func TestHistoryPersists(t *testing.T) {
	c := testController(t)
	for i := range 3 {
		c.mu.Lock()
		c.recordJobLocked(Job{Name: string(rune('a' + i)), Finished: time.Unix(int64(i), 0)})
		c.mu.Unlock()
	}
	c2 := testController(t)
	c2.cfg.StateDir = c.cfg.StateDir
	c2.loadHistory()
	if len(c2.jobs) != 3 || c2.jobs[0].Name != "c" || c2.jobs[2].Name != "a" {
		t.Fatalf("history not restored newest-first: %+v", c2.jobs)
	}
	if c2.jobs[0].Seq != 3 || c2.jobs[2].Seq != 1 {
		t.Fatalf("sequence numbers: %d..%d, want 3..1", c2.jobs[0].Seq, c2.jobs[2].Seq)
	}
}

func TestEventsPersistAndNotify(t *testing.T) {
	c := testController(t)
	ch := c.Changed()
	c.info("one")
	select {
	case <-ch:
	default:
		t.Fatal("an event did not signal a change")
	}
	c.warn("two")
	c2 := testController(t)
	c2.cfg.StateDir = c.cfg.StateDir
	c2.loadEvents()
	if len(c2.events) != 2 || c2.events[0].Text != "two" || c2.events[0].Level != "warn" || c2.events[0].Seq != 2 {
		t.Fatalf("events not restored newest-first: %+v", c2.events)
	}
}

func TestQueueTimeExactness(t *testing.T) {
	c := testController(t)
	at := time.Now().Add(-time.Minute)
	// Heard of first without a queue time: an estimate. A later message with GitHub's time wins.
	c.noteQueued(&scaleset.JobMessageBase{JobID: "1"}, at)
	if q := c.queueTime(&scaleset.JobMessageBase{JobID: "1"}, false); q.exact || !q.t.Equal(at) {
		t.Fatalf("estimate: %+v", q)
	}
	real := at.Add(-time.Hour)
	c.noteQueued(&scaleset.JobMessageBase{JobID: "1", QueueTime: real}, time.Time{})
	if q := c.queueTime(&scaleset.JobMessageBase{JobID: "1"}, true); !q.exact || !q.t.Equal(real) {
		t.Fatalf("exact: %+v", q)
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

// The message handlers run under the scale-set listener; a deadlock there stops the listener
// (the scale set shows offline on GitHub) and everything else that takes the controller's lock.
func TestJobMessagesDontDeadlock(t *testing.T) {
	c := testController(t)
	c.runners["r1"] = &Runner{Name: "r1", Started: time.Now()}
	q := time.Now().Add(-time.Minute)
	base := scaleset.JobMessageBase{JobID: "7", QueueTime: q}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.noteQueued(&base, time.Now())
		c.jobStarted(&scaleset.JobStarted{JobMessageBase: base, RunnerName: "r1"})
		delete(c.runners, "r1") // no container to retire
		c.jobCompleted(context.Background(), &scaleset.JobCompleted{JobMessageBase: scaleset.JobMessageBase{JobID: "7"}, RunnerName: "r1"})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("job message handlers deadlocked")
	}
	if len(c.jobs) != 1 || !c.jobs[0].Queued.Equal(q) {
		t.Fatalf("history = %+v, want one job queued at %v", c.jobs, q)
	}
}
