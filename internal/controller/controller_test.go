package controller

import (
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
	c := &Controller{queuedAt: map[int64]time.Time{}}
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// JobAvailable without a queue time: the arrival time is kept; later messages don't move it.
	c.noteQueued(&scaleset.JobMessageBase{RunnerRequestID: 1}, t0)
	c.noteQueued(&scaleset.JobMessageBase{RunnerRequestID: 1, ScaleSetAssignTime: t0.Add(time.Minute)}, t0.Add(2*time.Minute))
	if got := c.queueTime(&scaleset.JobMessageBase{RunnerRequestID: 1}, false); !got.Equal(t0) {
		t.Fatalf("queue time from JobAvailable = %v, want %v", got, t0)
	}
	// JobCompleted carries no queue time: the remembered one is used, then forgotten.
	if got := c.queueTime(&scaleset.JobMessageBase{RunnerRequestID: 1}, true); !got.Equal(t0) {
		t.Fatalf("queue time at completion = %v, want %v", got, t0)
	}
	if _, ok := c.queuedAt[1]; ok {
		t.Fatal("completed job still remembered")
	}
	// A queue time in the message wins; the scale-set assign time is the fallback.
	c.noteQueued(&scaleset.JobMessageBase{RunnerRequestID: 2, ScaleSetAssignTime: t0}, t0.Add(time.Hour))
	if got := c.queueTime(&scaleset.JobMessageBase{RunnerRequestID: 2}, true); !got.Equal(t0) {
		t.Fatalf("fallback to scale-set assign time = %v, want %v", got, t0)
	}
	q := t0.Add(-time.Minute)
	if got := c.queueTime(&scaleset.JobMessageBase{RunnerRequestID: 3, QueueTime: q}, true); !got.Equal(q) {
		t.Fatalf("queue time from the message = %v, want %v", got, q)
	}
}
