package runners

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/HeartwinJ/gha-runners/internal/config"
)

func TestKeepImage(t *testing.T) {
	ids := map[string]string{"a:1": "sha256:one", "a:2": "sha256:two"}
	held := map[string]map[string]string{} // container ID -> labels
	creates := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.51")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			list := []map[string]any{}
			for id, l := range held {
				list = append(list, map[string]any{"Id": id, "Labels": l})
			}
			_ = json.NewEncoder(w).Encode(list)
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct{ Labels map[string]string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			creates++
			id := "keep" + string(rune('0'+creates))
			held[id] = body.Labels
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id})
		case r.Method == http.MethodDelete:
			delete(held, path.Base(r.URL.Path))
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/images/"):
			_, ref, _ := strings.Cut(r.URL.Path, "/images/")
			id, ok := ids[strings.TrimSuffix(ref, "/json")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such image"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id})
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	t.Setenv("DOCKER_TLS_VERIFY", "")
	d, err := New(&config.Config{ScaleSetName: "s"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	keep := func(ref string, wantCreates int) {
		t.Helper()
		if err := d.KeepImage(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if creates != wantCreates || len(held) != 1 {
			t.Fatalf("%s: %d created, held %v; want %d created, 1 held", ref, creates, held, wantCreates)
		}
	}
	keep("a:1", 1)
	keep("a:1", 1) // already held
	keep("a:2", 2) // switched: the old one is released
	ids["a:2"] = "sha256:three"
	keep("a:2", 3) // the tag moved to a new image
	if d.ImageMissing(ctx, "a:2") || !d.ImageMissing(ctx, "a:9") {
		t.Fatal("ImageMissing is wrong")
	}
}
