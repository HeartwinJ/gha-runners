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
