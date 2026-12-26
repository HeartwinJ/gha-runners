package controller

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/actions/scaleset"

	"github.com/HeartwinJ/gha-runners/internal/runners"
)

const goneImage = "localhost/gha-runner:2.339.1-20261225-1128"

// imageController has a controller whose active image is gone. present lists the images that
// exist; selfTest is the self-test's last output line.
func imageController(t *testing.T, present map[string]bool, selfTest string) *Controller {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.51")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"st"}`))
		case strings.HasSuffix(r.URL.Path, "/wait"):
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		case strings.HasSuffix(r.URL.Path, "/logs"):
			head := make([]byte, 8)
			head[0] = 1 // stdout
			binary.BigEndian.PutUint32(head[4:], uint32(len(selfTest)))
			_, _ = w.Write(append(head, selfTest...))
		case strings.Contains(r.URL.Path, "/images/"):
			_, ref, _ := strings.Cut(r.URL.Path, "/images/")
			if !present[strings.TrimSuffix(ref, "/json")] {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such image"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:x",
				"Config": map[string]any{"Labels": map[string]string{runners.LabelRunnerVersion: "2.338.2"}}})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	t.Setenv("DOCKER_TLS_VERIFY", "")
	c := testController(t)
	c.cfg.Image, c.cfg.AutoUpdate = "localhost/gha-runner:dev", true
	c.image, c.update.RunnerVersion = goneImage, "2.339.1"
	c.rebuildNow, c.imageCheck = make(chan struct{}, 1), make(chan struct{}, 1)
	d, err := runners.New(c.cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.docker = d
	return c
}

func TestMissingImageFallsBack(t *testing.T) {
	c := imageController(t, map[string]bool{"localhost/gha-runner:dev": true}, "self-test: 0 failures\n")
	ctx := context.Background()
	for range 3 {
		if _, missing := c.checkImage(ctx); !missing {
			t.Fatal("image not reported missing")
		}
	}
	if len(c.events) != 1 {
		t.Fatalf("%d events for one missing image, want 1", len(c.events))
	}
	// No runner is registered with GitHub meanwhile (c.gh is nil: trying would panic).
	c.lastStats = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := c.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if !c.Snapshot().ImageMissing {
		t.Fatal("status does not show the missing image")
	}
	if !c.recoverImage(ctx, goneImage) {
		t.Fatal("not recovered")
	}
	if c.image != c.cfg.Image || c.update.RunnerVersion != "2.338.2" || c.Snapshot().ImageMissing || len(c.rebuildNow) != 1 {
		t.Fatalf("image %s, version %s, %d rebuilds requested", c.image, c.update.RunnerVersion, len(c.rebuildNow))
	}
}

func TestMissingImageWithoutFallback(t *testing.T) {
	for name, tc := range map[string]struct {
		present map[string]bool
		out     string
	}{
		"fallback gone too":  {nil, ""},
		"fallback is broken": {map[string]bool{"localhost/gha-runner:dev": true}, "self-test: 2 failures\n"},
	} {
		t.Run(name, func(t *testing.T) {
			c := imageController(t, tc.present, tc.out)
			c.checkImage(context.Background())
			if c.recoverImage(context.Background(), goneImage) {
				t.Fatal("reported as recovered")
			}
			if c.image != goneImage || !c.Snapshot().ImageMissing || len(c.rebuildNow) != 1 {
				t.Fatalf("image %s, %d rebuilds requested", c.image, len(c.rebuildNow))
			}
		})
	}
}
