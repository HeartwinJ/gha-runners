package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strings"
)

// static holds the UI assets. app.css, htmx.min.js, inter.woff2, favicon.svg and icons_gen.go are
// built by internal/web/ui (npm run build) and committed, so building the controller needs only Go.
//
//go:embed static
var staticFiles embed.FS

var (
	staticFS = must(fs.Sub(staticFiles, "static"))
	// assetHash maps each file to a short content hash, used as ?v= so browsers can cache forever.
	assetHash = hashAssets()
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func hashAssets() map[string]string {
	out := map[string]string{}
	_ = fs.WalkDir(staticFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(staticFS, path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		out[path] = hex.EncodeToString(sum[:])[:12]
		return nil
	})
	return out
}

// assetURL is the cache-busting URL of a static file.
func assetURL(name string) string {
	h, ok := assetHash[name]
	if !ok {
		panic("unknown static asset " + name)
	}
	return "/static/" + name + "?v=" + h
}

// serveStatic serves the embedded assets (no session needed: the login page uses them). Versioned
// URLs are immutable; anything else is revalidated.
func serveStatic() http.Handler {
	files := http.StripPrefix("/static/", http.FileServerFS(staticFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}
