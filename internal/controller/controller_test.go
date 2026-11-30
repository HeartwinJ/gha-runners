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
