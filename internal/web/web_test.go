package web

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/controller"
	"github.com/HeartwinJ/gha-runners/internal/github"
	"github.com/HeartwinJ/gha-runners/internal/runners"
)

func TestStatusPageRenders(t *testing.T) {
	now := time.Now()
	s := controller.Status{
		Phase: "running", ScaleSet: "gha-runners", ScaleSetID: 1, Labels: []string{"self-hosted", "ARM64"},
		MaxRunners: 2, Image: "img", Since: now, Version: "test",
		SelfTest: &runners.SelfTestResult{Failures: 1, Duration: time.Second, Output: "FAIL <x>"},
		Runners: []controller.Runner{
			{Name: "r1", Started: now, Job: &controller.Job{Repo: "o/r", Workflow: "ci.yml", Name: "build"}},
			{Name: "r2", Started: now, Finishing: now},
			{Name: "r3", Started: now, Adopted: true},
		},
		Safeguards: controller.Safeguards{DiskFree: 3 << 30, MinFreeDisk: 15 << 30, DiskLow: true, Stuck: 1, StuckAfter: 10 * time.Minute,
			Queued: []github.QueuedJob{{Repo: "o/r", Workflow: "CI", Name: "lint", Created: now.Add(-time.Hour), URL: "https://example.com/j"}}},
		Update: controller.UpdateStatus{Enabled: true, RunnerVersion: "2.338.2", Latest: "2.339.0", Result: "building x", CheckedAt: now},
		Jobs:   []controller.Job{{Repo: "o/r", Name: "build", Result: "succeeded", Queued: now, Assigned: now, Finished: now}},
	}
	var b bytes.Buffer
	if err := page.Execute(&b, s); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"r1", "(finishing)", "(adopted)", "disk low", "3.0 GiB", "waiting over 10m0s", "lint", "2.338.2", "building x", "succeeded", "FAIL &lt;x&gt;"} {
		if !strings.Contains(out, want) {
			t.Errorf("status page lacks %q", want)
		}
	}
}
