package controller

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/runners"
)

// Changing the labels deletes the scale set; that must wait for running jobs and not touch them.
func TestDrainWaitsForJobs(t *testing.T) {
	state := "running"
	var removed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.51")
		switch {
		case r.Method == http.MethodDelete:
			removed.Add(1)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "abc", "State": state,
				"Labels": map[string]string{runners.LabelRunner: "r1"}}})
		case strings.HasSuffix(r.URL.Path, "/logs"):
			line := "Running job: build\n"
			head := make([]byte, 8)
			head[0] = 1 // stdout
			binary.BigEndian.PutUint32(head[4:], uint32(len(line)))
			_, _ = w.Write(append(head, line...))
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	t.Setenv("DOCKER_TLS_VERIFY", "")
	c := testController(t)
	d, err := runners.New(c.cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.docker = d

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := c.drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain with a running job returned %v; want it to keep waiting", err)
	}
	if c.status.Phase != "draining" || removed.Load() != 0 {
		t.Fatalf("phase %q, %d removed", c.status.Phase, removed.Load())
	}
	state = "exited" // the job finished
	if err := c.drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}
