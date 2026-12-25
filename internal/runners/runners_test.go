package runners

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/HeartwinJ/gha-runners/internal/config"
)

// fakeDocker answers container lists from byRole (role -> container ID) and records removals.
func fakeDocker(t *testing.T, byRole map[string]string) (*Docker, *[]string) {
	t.Helper()
	var removed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.51")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			list := []map[string]any{}
			for role, id := range byRole {
				if strings.Contains(r.URL.Query().Get("filters"), LabelRole+"="+role+`"`) {
					list = append(list, map[string]any{"Id": id})
				}
			}
			_ = json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodDelete:
			removed = append(removed, filepath.Base(r.URL.Path))
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	t.Setenv("DOCKER_TLS_VERIFY", "")
	d, err := New(&config.Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return d, &removed
}

func TestCleanupHelpers(t *testing.T) {
	d, removed := fakeDocker(t, map[string]string{roleRunner: "job", roleSelfTest: "st", roleBuilder: "bld", roleInspect: "ins"})
	left := filepath.Join(d.cfg.StateDir, buildDirPrefix+"abc")
	keep := filepath.Join(d.cfg.StateDir, "docker-config")
	for _, dir := range []string{left, keep} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.CleanupHelpers(context.Background()); err != nil {
		t.Fatal(err)
	}
	slices.Sort(*removed)
	if !slices.Equal(*removed, []string{"bld", "ins", "st"}) {
		t.Fatalf("removed %v; want the helpers and never the runner", *removed)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatal("old build context kept")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("builder config removed")
	}
}

// A rebuild from cached layers would install no updates and keep the old creation date.
func TestRebuildDoesNotUseCache(t *testing.T) {
	if !strings.Contains(builderScript, "--no-cache") {
		t.Fatal("builderScript builds from cache")
	}
}
