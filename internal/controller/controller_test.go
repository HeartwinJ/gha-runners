package controller

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

func TestSameLabels(t *testing.T) {
	a := []scaleset.Label{{Name: "self-hosted"}, {Name: "Linux"}, {Name: "ARM64"}}
	b := []scaleset.Label{{Name: "arm64"}, {Name: "linux"}, {Name: "Self-Hosted"}}
	if !sameLabels(a, b) {
		t.Error("labels differing only in case and order should match")
	}
	if sameLabels(a, b[:2]) {
		t.Error("different label sets should not match")
	}
}

func TestWorkflowName(t *testing.T) {
	for in, want := range map[string]string{
		"octo/repo/.github/workflows/ci.yml@refs/heads/main": "ci.yml",
		"ci.yml": "ci.yml",
		"":       "",
	} {
		if got := workflowName(in); got != want {
			t.Errorf("workflowName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestActiveRunnersExcludesFinishing(t *testing.T) {
	c := &Controller{runners: map[string]*Runner{
		"a": {Name: "a"},
		"b": {Name: "b", Finishing: time.Now()},
		"c": {Name: "c", Job: &Job{}},
	}}
	if got := c.activeRunnersLocked(); got != 2 {
		t.Fatalf("activeRunnersLocked = %d, want 2", got)
	}
}

func TestNewerOrEqual(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"2.338.2", "2.338.2", true},
		{"2.339.0", "2.338.2", true},
		{"2.338.10", "2.338.9", true},
		{"2.338.2", "2.339.0", false},
		{"", "2.338.2", false},
		{"2.338.2", "", true},
	} {
		if got := newerOrEqual(c.a, c.b); got != c.want {
			t.Errorf("newerOrEqual(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestImageRepo(t *testing.T) {
	for in, want := range map[string]string{
		"localhost/gha-runner:dev":     "localhost/gha-runner",
		"registry:5000/gha-runner":     "registry:5000/gha-runner",
		"registry:5000/gha-runner:2.3": "registry:5000/gha-runner",
	} {
		if got := imageRepo(in); got != want {
			t.Errorf("imageRepo(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOldImages(t *testing.T) {
	refs := []string{
		"localhost/gha-runner:dev",                   // configured
		"localhost/gha-runner:2.339.0-20261220-0300", // active
		"localhost/gha-runner:2.338.2-20261213-0300", // superseded
		"localhost/gha-runner:mine",                  // someone's own tag
		"localhost/other:2.338.2-20261213-0300",      // another repository
	}
	got := oldImages(refs, refs[0], refs[1])
	if len(got) != 1 || got[0] != refs[2] {
		t.Fatalf("oldImages = %v, want only %s", got, refs[2])
	}
}

func TestWithoutURL(t *testing.T) {
	_, err := http.Get("http://127.0.0.1:1/services/SECRET")
	if err == nil || !strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("expected an error naming the URL, got %v", err)
	}
	if got := withoutURL(err).Error(); strings.Contains(got, "SECRET") {
		t.Fatalf("webhook secret in %q", got)
	}
}

func TestQueueCheckPause(t *testing.T) {
	for calls, want := range map[int64]time.Duration{0: queueRecheckMin, 5: queueRecheckMin, 100: 3 * time.Minute, 1000: 30 * time.Minute} {
		if got := queueCheckPause(calls); got != want {
			t.Errorf("queueCheckPause(%d) = %v, want %v", calls, got, want)
		}
	}
}

func TestBetween(t *testing.T) {
	now := time.Now()
	if got := between(time.Time{}, now); got != "unknown" {
		t.Errorf("unset start: %s", got)
	}
	if got := between(now, now.Add(90*time.Second)); got != "1m30s" {
		t.Errorf("90 s: %s", got)
	}
}

func TestContainerGone(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		r    Runner
		want bool
	}{
		{"new runner, container not created yet", Runner{Started: now.Add(-30 * time.Second)}, false},
		{"running runner whose container vanished", Runner{Started: now.Add(-10 * time.Minute)}, true},
		{"finished runner, container being removed", Runner{Started: now.Add(-10 * time.Minute), Finishing: now.Add(-5 * time.Second)}, false},
		{"finished runner, removal never completed", Runner{Started: now.Add(-10 * time.Minute), Finishing: now.Add(-retireStale)}, true},
	}
	for _, tc := range cases {
		if got := containerGone(&tc.r, now); got != tc.want {
			t.Errorf("%s: containerGone = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSlotFreeLongEnough(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name       string
		atCapacity bool
		slotFreed  time.Time
		want       bool
	}{
		{"all runners busy", true, time.Time{}, false},
		{"slot freed a second ago (next runner starting)", false, now.Add(-time.Second), false},
		{"slot free for longer than the grace period", false, now.Add(-slotFreeGrace), true},
		{"never at capacity since start", false, time.Time{}, true},
	}
	for _, tc := range cases {
		if got := slotFreeLongEnough(tc.atCapacity, tc.slotFreed, now); got != tc.want {
			t.Errorf("%s: slotFreeLongEnough = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestQueueTime(t *testing.T) {
	c := &Controller{queuedAt: map[string]queuedTime{}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	avail := func(job string, req int64) *scaleset.JobMessageBase {
		return &scaleset.JobMessageBase{JobID: job, RunnerRequestID: req}
	}
	later := func(job string) *scaleset.JobMessageBase { return &scaleset.JobMessageBase{JobID: job} } // no request ID

	// Two jobs available at different times; their later messages carry only the job ID.
	c.noteQueued(avail("a", 1), t0)
	c.noteQueued(avail("b", 2), t0.Add(time.Minute))
	c.noteQueued(later("a"), time.Time{}) // JobStarted doesn't move the queue time
	if got := c.queueTime(later("a"), false).t; !got.Equal(t0) {
		t.Fatalf("job a at start = %v, want %v", got, t0)
	}
	if got := c.queueTime(later("b"), true).t; !got.Equal(t0.Add(time.Minute)) {
		t.Fatalf("job b at completion = %v, want %v", got, t0.Add(time.Minute))
	}
	if got := c.queueTime(later("a"), true).t; !got.Equal(t0) {
		t.Fatalf("job a at completion = %v, want %v", got, t0)
	}
	// Messages without any ID never share an entry (the bug: every job got the previous one's time).
	c.noteQueued(&scaleset.JobMessageBase{}, t0)
	if got := c.queueTime(&scaleset.JobMessageBase{}, true).t; !got.IsZero() {
		t.Fatalf("job without IDs got queue time %v", got)
	}
	// A job first seen at JobStarted (e.g. queued before a restart) gets no made-up queue time.
	c.noteQueued(later("c"), time.Time{})
	if got := c.queueTime(later("c"), true).t; !got.IsZero() {
		t.Fatalf("job first seen at start got queue time %v", got)
	}
	// The scale-set assign time is the fallback; a queue time in the message wins.
	c.noteQueued(&scaleset.JobMessageBase{JobID: "d", ScaleSetAssignTime: t0}, t0.Add(time.Hour))
	if got := c.queueTime(later("d"), true).t; !got.Equal(t0) {
		t.Fatalf("fallback to scale-set assign time = %v, want %v", got, t0)
	}
	q := t0.Add(-time.Minute)
	if got := c.queueTime(&scaleset.JobMessageBase{JobID: "e", QueueTime: q}, true).t; !got.Equal(q) {
		t.Fatalf("queue time from the message = %v, want %v", got, q)
	}
	if len(c.queuedAt) != 2 { // a's and b's request-ID aliases, dropped later by the 24 h pruning
		t.Fatalf("entries left: %v", c.queuedAt)
	}
}
