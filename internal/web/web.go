// Package web serves the status page (password-protected) and an unauthenticated health check.
package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/controller"
)

// Handler returns the HTTP handler for the status page.
//
//	/healthz      200 while the controller runs and the self-test passed, 503 otherwise (no auth)
//	/             status page (HTTP basic auth, any user name, password GHA_RUNNERS_UI_PASSWORD)
//	/api/status   the same data as JSON (same auth)
func Handler(c *controller.Controller, password string, log *slog.Logger) http.Handler {
	want := sha256.Sum256([]byte(password))
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, pw, ok := r.BasicAuth()
			got := sha256.Sum256([]byte(pw))
			if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				time.Sleep(500 * time.Millisecond) // slow down guessing
				w.Header().Set("WWW-Authenticate", `Basic realm="gha-runners", charset="UTF-8"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		s := c.Snapshot()
		if s.Phase == "stopped" {
			http.Error(w, s.Phase+": "+s.Problem, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(s.Phase + "\n"))
	})
	mux.HandleFunc("GET /api/status", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(c.Snapshot())
	}))
	// POST /api/rebuild: rebuild + self-test the runner image now. Requires the X-GHA-Runners header:
	// browsers can't add it cross-site without a CORS preflight (which this server never approves),
	// so a malicious page can't trigger it through a browser's saved basic-auth login.
	mux.HandleFunc("POST /api/rebuild", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-GHA-Runners") == "" {
			http.Error(w, "missing X-GHA-Runners header", http.StatusForbidden)
			return
		}
		if !c.RequestRebuild() {
			http.Error(w, "auto-update is off or a rebuild is already pending", http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("rebuild requested; see the status page\n"))
	}))
	mux.HandleFunc("GET /{$}", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
		if err := page.Execute(w, c.Snapshot()); err != nil {
			log.Error("render status page", "error", err)
		}
	}))
	return mux
}

var page = template.Must(template.New("status").Funcs(template.FuncMap{
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return time.Since(t).Round(time.Second).String() + " ago"
	},
	"gib": func(b int64) string {
		if b < 0 {
			return "unknown"
		}
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	},
	"dur": func(a, b time.Time) string {
		if a.IsZero() || b.IsZero() {
			return "-"
		}
		return max(b.Sub(a), 0).Round(time.Second).String()
	},
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="10"><title>gha-runners</title>
<style>
:root{color-scheme:light dark;--fg:#1b1f24;--muted:#59636e;--bg:#fff;--line:#d1d9e0;--ok:#1a7f37;--bad:#cf222e;--warn:#9a6700}
@media (prefers-color-scheme:dark){:root{--fg:#e6edf3;--muted:#9198a1;--bg:#0d1117;--line:#3d444d;--ok:#3fb950;--bad:#f85149;--warn:#d29922}}
body{font:14px/1.5 system-ui,sans-serif;color:var(--fg);background:var(--bg);margin:0 auto;max-width:72rem;padding:1rem}
h1{font-size:1.3rem;margin:.2rem 0}h2{font-size:1rem;margin:1.5rem 0 .4rem}
table{border-collapse:collapse;width:100%}td,th{border-bottom:1px solid var(--line);padding:.35rem .5rem;text-align:left;vertical-align:top}
th{color:var(--muted);font-weight:500}.muted{color:var(--muted)}.ok{color:var(--ok)}.bad{color:var(--bad)}.warn{color:var(--warn)}
.wrap{overflow-x:auto}pre{white-space:pre-wrap;font-size:12px}
</style></head><body>
<h1>gha-runners <span class="muted">{{.Version}}</span></h1>
<p>Status: <strong class="{{if eq .Phase "running"}}ok{{else if eq .Phase "stopped"}}bad{{else}}warn{{end}}">{{.Phase}}</strong>
{{if .Problem}} <span class="bad">— {{.Problem}}</span>{{end}}<br>
<span class="muted">Scale set</span> {{.ScaleSet}}{{if .ScaleSetID}} (#{{.ScaleSetID}}){{end}} · <span class="muted">labels</span> {{range $i, $l := .Labels}}{{if $i}}, {{end}}{{$l}}{{end}}
· <span class="muted">max runners</span> {{.MaxRunners}} · <span class="muted">image</span> {{.Image}} · <span class="muted">up</span> {{ago .Since}}</p>
<p><span class="muted">GitHub:</span> {{.Stats.TotalAvailableJobs}} waiting · {{.Stats.TotalAssignedJobs}} assigned · {{.Stats.TotalRunningJobs}} running ·
{{.Stats.TotalRegisteredRunners}} runners registered ({{.Stats.TotalBusyRunners}} busy)</p>
{{with .Safeguards}}<p><span class="muted">Disk free:</span> <span class="{{if .DiskLow}}bad{{else}}ok{{end}}">{{gib .DiskFree}}</span>
<span class="muted">(runners start above {{gib .MinFreeDisk}})</span>{{if .DiskLow}} <strong class="bad">— disk low, no new runners start</strong>{{end}}
· <span class="muted">matching jobs queued:</span> {{len .Queued}}{{if .Stuck}} <strong class="bad">({{.Stuck}} waiting over {{.StuckAfter}})</strong>{{end}}
<span class="muted">checked {{ago .CheckedAt}}</span>{{if .CheckError}} <span class="bad">check failed: {{.CheckError}}</span>{{end}}</p>
{{if .Queued}}<div class="wrap"><table><tr><th>Waiting since</th><th>Repository</th><th>Workflow</th><th>Job</th></tr>
{{range .Queued}}<tr><td>{{ago .Created}}</td><td>{{.Repo}}</td><td>{{.Workflow}}</td><td><a href="{{.URL}}">{{.Name}}</a></td></tr>{{end}}
</table></div>{{end}}{{end}}
{{with .Update}}<p><span class="muted">Runner version:</span> {{if .RunnerVersion}}{{.RunnerVersion}}{{else}}unknown{{end}}
{{if .Enabled}}· <span class="muted">auto-update:</span> {{if .Result}}{{.Result}}{{else}}first check pending{{end}}{{if .Latest}} (latest release {{.Latest}}, checked {{ago .CheckedAt}}){{end}}{{else}}· <span class="muted">auto-update off</span>{{end}}</p>{{end}}
{{with .SelfTest}}<p><span class="muted">Image self-test:</span> <span class="{{if eq .Failures 0}}ok{{else}}bad{{end}}">{{.Failures}} failure(s)</span> in {{.Duration}}</p>
{{if ne .Failures 0}}<pre>{{.Output}}</pre>{{end}}{{end}}
<h2>Runners</h2>
{{if .Runners}}<div class="wrap"><table><tr><th>Runner</th><th>Started</th><th>Job</th></tr>
{{range .Runners}}<tr><td>{{.Name}}{{if not .Finishing.IsZero}} <span class="muted">(finishing)</span>{{end}}{{if .Adopted}} <span class="muted">(adopted)</span>{{end}}</td><td>{{ago .Started}}</td><td>{{with .Job}}{{.Repo}} · {{.Workflow}} · {{.Name}}{{else}}<span class="muted">{{if .Adopted}}job unknown (from before a restart){{else}}waiting for its job{{end}}</span>{{end}}</td></tr>{{end}}
</table></div>{{else}}<p class="muted">None running.</p>{{end}}
<h2>Recent jobs</h2>
{{if .Jobs}}<div class="wrap"><table><tr><th>Finished</th><th>Repository</th><th>Workflow</th><th>Job</th><th>Result</th><th>Queued</th><th>Ran</th></tr>
{{range .Jobs}}<tr><td>{{ago .Finished}}</td><td>{{.Repo}}</td><td>{{.Workflow}}</td><td>{{.Name}}</td>
<td class="{{if eq .Result "succeeded"}}ok{{else if eq .Result "canceled"}}warn{{else}}bad{{end}}">{{.Result}}</td>
<td>{{dur .Queued .Assigned}}</td><td>{{dur .Assigned .Finished}}</td></tr>{{end}}
</table></div>{{else}}<p class="muted">No jobs yet.</p>{{end}}
</body></html>`))
