package web

import (
	"fmt"
	"html/template"
	"time"
)

var pages = template.Must(template.New("").Funcs(template.FuncMap{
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
	"resultClass": func(r string) string {
		switch r {
		case "succeeded":
			return "ok"
		case "canceled", "skipped":
			return "warn"
		}
		return "bad"
	},
	"seq": func(n int) []int {
		out := make([]int, n)
		for i := range out {
			out[i] = i + 1
		}
		return out
	},
}).Parse(`
{{define "head"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
{{if .}}<meta http-equiv="refresh" content="{{.}}">{{end}}<title>gha-runners</title>
<style>
:root{color-scheme:light dark;--fg:#1b1f24;--muted:#59636e;--bg:#fff;--panel:#f6f8fa;--line:#d1d9e0;--ok:#1a7f37;--bad:#cf222e;--warn:#9a6700;--accent:#0969da}
@media (prefers-color-scheme:dark){:root{--fg:#e6edf3;--muted:#9198a1;--bg:#0d1117;--panel:#151b23;--line:#3d444d;--ok:#3fb950;--bad:#f85149;--warn:#d29922;--accent:#4493f8}}
body{font:14px/1.5 system-ui,sans-serif;color:var(--fg);background:var(--bg);margin:0 auto;max-width:72rem;padding:1rem}
h1{font-size:1.3rem;margin:.2rem 0}h2{font-size:1rem;margin:1.5rem 0 .4rem}a{color:var(--accent)}
nav{display:flex;gap:1rem;align-items:center;flex-wrap:wrap;border-bottom:1px solid var(--line);padding-bottom:.5rem;margin-bottom:1rem}
nav .grow{flex:1}nav form{margin:0}
table{border-collapse:collapse;width:100%}td,th{border-bottom:1px solid var(--line);padding:.35rem .5rem;text-align:left;vertical-align:top}
th{color:var(--muted);font-weight:500}.muted{color:var(--muted)}.ok{color:var(--ok)}.bad{color:var(--bad)}.warn{color:var(--warn)}
.wrap{overflow-x:auto}pre{white-space:pre-wrap;font-size:12px;background:var(--panel);padding:.75rem;border-radius:6px}
.panel{background:var(--panel);border:1px solid var(--line);border-radius:6px;padding:.75rem 1rem;margin:.75rem 0}
.controls{display:flex;gap:.75rem;flex-wrap:wrap;align-items:center}.controls form{margin:0;display:flex;gap:.4rem;align-items:center}
button,select,input{font:inherit;color:inherit;background:var(--bg);border:1px solid var(--line);border-radius:6px;padding:.3rem .7rem}
button{cursor:pointer}button.primary{background:var(--accent);border-color:var(--accent);color:#fff}
.msg{border-left:3px solid var(--accent);padding:.4rem .8rem;background:var(--panel)}
</style></head><body>{{end}}

{{define "nav"}}<nav><strong>gha-runners</strong><a href="/">Dashboard</a><a href="/history">History</a><a href="/software">Software</a>
<span class="grow"></span><form method="post" action="/logout"><button type="submit">Sign out</button></form></nav>{{end}}

{{define "login"}}{{template "head" 0}}
<main style="max-width:22rem;margin:15vh auto">
<h1>gha-runners</h1>
{{with .Error}}<p class="bad">{{.}}</p>{{end}}
<form method="post" action="/login" class="panel">
<p><label for="pw">Password</label><br><input id="pw" type="password" name="password" autocomplete="current-password" autofocus required style="width:100%;box-sizing:border-box"></p>
<p><button class="primary" type="submit">Sign in</button></p>
</form></main></body></html>{{end}}

{{define "dashboard"}}{{template "head" 15}}{{template "nav"}}{{$S := .S}}
{{with .Msg}}<p class="msg">{{.}}</p>{{end}}
<p>Status: <strong class="{{if eq $S.Phase "running"}}ok{{else if eq $S.Phase "stopped"}}bad{{else}}warn{{end}}">{{$S.Phase}}</strong>
{{if $S.Paused}} <strong class="warn">· paused (no new jobs)</strong>{{end}}
{{if $S.Problem}} <span class="bad">— {{$S.Problem}}</span>{{end}} <span class="muted">· version {{$S.Version}} · up {{ago $S.Since}}</span><br>
<span class="muted">Scale set</span> {{$S.ScaleSet}}{{if $S.ScaleSetID}} (#{{$S.ScaleSetID}}){{end}} · <span class="muted">labels</span> {{range $i, $l := $S.Labels}}{{if $i}}, {{end}}{{$l}}{{end}}
· <span class="muted">image</span> {{$S.Image}}</p>
<div class="panel controls">
{{if $S.Paused}}<form method="post" action="/control/resume"><button class="primary" type="submit">Resume taking jobs</button></form>
{{else}}<form method="post" action="/control/pause"><button type="submit">Pause (finish running jobs, take no new ones)</button></form>{{end}}
<form method="post" action="/control/max"><label for="max">Max runners</label>
<select id="max" name="max">{{range seq .Limit}}<option value="{{.}}"{{if eq . $S.MaxRunners}} selected{{end}}>{{.}}</option>{{end}}</select>
<button type="submit">Set</button></form>
<form method="post" action="/control/rebuild"><button type="submit">Rebuild runner image</button></form>
</div>
<p><span class="muted">GitHub:</span> {{$S.Stats.TotalAvailableJobs}} waiting · {{$S.Stats.TotalAssignedJobs}} assigned · {{$S.Stats.TotalRunningJobs}} running ·
{{$S.Stats.TotalRegisteredRunners}} runners registered ({{$S.Stats.TotalBusyRunners}} busy) · <span class="muted">max runners</span> {{$S.MaxRunners}}</p>
{{with $S.Safeguards}}<p><span class="muted">Disk free:</span> <span class="{{if .DiskLow}}bad{{else}}ok{{end}}">{{gib .DiskFree}}</span>
<span class="muted">(runners start above {{gib .MinFreeDisk}})</span>{{if .DiskLow}} <strong class="bad">— disk low, no new runners start</strong>{{end}}
· <span class="muted">matching jobs queued:</span> {{len .Queued}}{{if .Stuck}} <strong class="bad">({{.Stuck}} waiting over {{.StuckAfter}})</strong>{{end}}
<span class="muted">checked {{ago .CheckedAt}}</span>{{if .CheckError}} <span class="bad">check failed: {{.CheckError}}</span>{{end}}</p>
{{if .Queued}}<div class="wrap"><table><tr><th>Waiting since</th><th>Repository</th><th>Workflow</th><th>Job</th></tr>
{{range .Queued}}<tr><td>{{ago .Created}}</td><td>{{.Repo}}</td><td>{{.Workflow}}</td><td><a href="{{.URL}}">{{.Name}}</a></td></tr>{{end}}
</table></div>{{end}}{{end}}
{{with $S.Update}}<p><span class="muted">Runner version:</span> {{if .RunnerVersion}}{{.RunnerVersion}}{{else}}unknown{{end}}
{{if .Enabled}}· <span class="muted">auto-update:</span> {{if .Result}}{{.Result}}{{else}}first check pending{{end}}{{if .Latest}} (latest release {{.Latest}}, checked {{ago .CheckedAt}}){{end}}{{else}}· <span class="muted">auto-update off</span>{{end}}</p>{{end}}
{{with $S.SelfTest}}<p><span class="muted">Image self-test:</span> <span class="{{if eq .Failures 0}}ok{{else}}bad{{end}}">{{.Failures}} failure(s)</span> in {{.Duration}}</p>
{{if ne .Failures 0}}<pre>{{.Output}}</pre>{{end}}{{end}}
<h2>Runners</h2>
{{if $S.Runners}}<div class="wrap"><table><tr><th>Runner</th><th>Started</th><th>Job</th><th></th></tr>
{{range $S.Runners}}<tr><td>{{.Name}}{{if not .Finishing.IsZero}} <span class="muted">(finishing)</span>{{end}}{{if .Adopted}} <span class="muted">(adopted)</span>{{end}}</td><td>{{ago .Started}}</td>
<td>{{with .Job}}{{if .URL}}<a href="{{.URL}}">{{.Repo}} · {{.Workflow}} · {{.Name}}</a>{{else}}{{.Repo}} · {{.Workflow}} · {{.Name}}{{end}}{{else}}<span class="muted">{{if .Adopted}}job unknown (from before a restart){{else}}waiting for its job{{end}}</span>{{end}}</td>
<td><a href="/runners/{{.Name}}/logs">logs</a></td></tr>{{end}}
</table></div>{{else}}<p class="muted">None running.</p>{{end}}
<h2>Recent jobs <a class="muted" href="/history" style="font-weight:400;font-size:.9em">(all)</a></h2>
{{template "jobs" $S.Jobs}}
</body></html>{{end}}

{{define "jobs"}}{{if .}}<div class="wrap"><table><tr><th>Finished</th><th>Repository</th><th>Workflow</th><th>Job</th><th>Result</th><th>Queued</th><th>Ran</th></tr>
{{range .}}<tr><td>{{ago .Finished}}</td><td>{{.Repo}}</td><td>{{.Workflow}}</td><td>{{if .URL}}<a href="{{.URL}}">{{.Name}}</a>{{else}}{{.Name}}{{end}}</td>
<td class="{{resultClass .Result}}">{{.Result}}</td><td>{{dur .Queued .Assigned}}</td><td>{{dur .Assigned .Finished}}</td></tr>{{end}}
</table></div>{{else}}<p class="muted">No jobs yet.</p>{{end}}{{end}}

{{define "history"}}{{template "head" 0}}{{template "nav"}}
<h1>Job history</h1>
<p class="muted">Last {{len .Jobs}} jobs: <span class="ok">{{.OK}} succeeded</span>, <span class="bad">{{.Failed}} failed</span>. Kept across restarts.</p>
{{template "jobs" .Jobs}}
</body></html>{{end}}

{{define "software"}}{{template "head" 0}}{{template "nav"}}
<h1>Runner image software</h1>
<p class="muted">{{.Image}}</p>
{{with .Error}}<p class="bad">{{.}}</p>{{end}}
{{if .Rows}}<div class="wrap"><table><tr><th>Tool</th><th>Version</th></tr>
{{range .Rows}}<tr>{{range .}}<td>{{.}}</td>{{end}}</tr>{{end}}</table></div>{{end}}
</body></html>{{end}}

{{define "logs"}}{{template "head" 10}}{{template "nav"}}
<h1>Runner {{.Name}}</h1>
<p class="muted">Last 500 lines of the runner container's output; step logs are on GitHub. Refreshes every 10 s.</p>
{{with .Error}}<p class="bad">{{.}}</p>{{else}}<pre>{{.Logs}}</pre>{{end}}
</body></html>{{end}}
`))
