package web

import (
	"fmt"
	"html/template"
	"strings"
	"time"
)

// human formats a duration for people: "42s", "5m 3s", "3h 12m", "2d 4h".
func human(d time.Duration) string {
	d = max(d, 0).Round(time.Second)
	s := int(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		if s%60 == 0 {
			return fmt.Sprintf("%dm", s/60)
		}
		return fmt.Sprintf("%dm %ds", s/60, s%60)
	case s < 86400:
		if s%3600/60 == 0 {
			return fmt.Sprintf("%dh", s/3600)
		}
		return fmt.Sprintf("%dh %dm", s/3600, s%3600/60)
	}
	if s%86400/3600 == 0 {
		return fmt.Sprintf("%dd", s/86400)
	}
	return fmt.Sprintf("%dd %dh", s/86400, s%86400/3600)
}

type navItem struct{ Key, Href, Label, Icon string }

var nav = []navItem{
	{"dashboard", "/", "Dashboard", "layout-dashboard"},
	{"history", "/history", "History", "history"},
	{"software", "/software", "Software", "package"},
}

var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"ago": func(t time.Time) template.HTML {
		if t.IsZero() {
			return "–"
		}
		d := time.Since(t)
		text := "just now"
		if d >= 5*time.Second {
			// Drop the seconds once it's over an hour: "3h 12m ago".
			if d >= time.Hour {
				d = d.Truncate(time.Minute)
			}
			text = human(d) + " ago"
		}
		return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s">%s</time>`,
			t.UTC().Format(time.RFC3339), t.UTC().Format("2006-01-02 15:04:05 UTC"), text))
	},
	"human": human,
	"gib": func(b int64) string {
		if b < 0 {
			return "unknown"
		}
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	},
	"dur": func(a, b time.Time) string {
		if a.IsZero() || b.IsZero() {
			return "–"
		}
		return human(b.Sub(a))
	},
	"result": func(r string) string {
		switch r {
		case "succeeded":
			return "succeeded"
		case "canceled", "skipped":
			return "canceled"
		}
		return "failed"
	},
	"icon": func(name, class string) template.HTML {
		p, ok := iconPaths[name]
		if !ok {
			panic("unknown icon " + name + " (add it to internal/web/ui/build.mjs)")
		}
		return template.HTML(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" class="` +
			template.HTMLEscapeString("shrink-0 "+class) + `">` + p + `</svg>`)
	},
	"asset":     assetURL,
	"lower":     strings.ToLower,
	"hasPrefix": strings.HasPrefix,
	"navItems":  func() []navItem { return nav },
	"pct": func(a, b int) int {
		if b <= 0 {
			return 0
		}
		return min(100, a*100/b)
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
<meta name="htmx-config" content='{"includeIndicatorStyles":false,"allowEval":false,"allowScriptTags":false,"historyEnabled":false}'>
<title>{{.}}{{if .}} · {{end}}gha-runners</title>
<link rel="icon" href="{{asset "favicon.svg"}}" type="image/svg+xml">
<link rel="preload" href="/static/inter.woff2" as="font" type="font/woff2" crossorigin>
<link rel="stylesheet" href="{{asset "app.css"}}">
<script src="{{asset "app.js"}}"></script>
<script src="{{asset "htmx.min.js"}}" defer></script>
</head>{{end}}

{{define "brand"}}<span class="flex items-center gap-2.5 font-semibold tracking-tight">
<span class="grid size-8 place-items-center rounded-lg bg-primary text-primary-content shadow-sm">{{icon "container" "size-4.5"}}</span>
<span class="hidden sm:inline">gha-runners</span></span>{{end}}

{{define "themeToggle"}}<button type="button" class="btn btn-ghost btn-sm btn-square" data-theme-toggle title="Theme" aria-label="Switch theme">
<span data-theme-icon="system">{{icon "monitor" "size-4"}}</span><span data-theme-icon="light" hidden>{{icon "sun" "size-4"}}</span><span data-theme-icon="dark" hidden>{{icon "moon" "size-4"}}</span>
</button>{{end}}

{{define "nav"}}<body class="min-h-screen">
<header class="sticky top-0 z-30 border-b border-base-300 bg-base-100/80 backdrop-blur supports-[backdrop-filter]:bg-base-100/70">
<div class="mx-auto flex h-14 max-w-7xl items-center gap-2 px-4 sm:gap-4 sm:px-6">
<a href="/" class="shrink-0">{{template "brand"}}</a>
<nav class="flex min-w-0 flex-1 items-center gap-1" aria-label="Main">
{{range $item := navItems}}<a href="{{$item.Href}}" class="btn btn-ghost btn-sm gap-2 font-medium {{if eq $item.Key $}}bg-base-200 text-base-content{{else}}text-base-content/70{{end}}"{{if eq $item.Key $}} aria-current="page"{{end}}>{{icon $item.Icon "size-4"}}<span class="hidden sm:inline">{{$item.Label}}</span></a>{{end}}
</nav>
<span class="badge badge-soft badge-warning badge-sm gap-1" data-offline hidden>{{icon "triangle-alert" "size-3"}}Offline</span>
{{template "themeToggle"}}
<form method="post" action="/logout"><button type="submit" class="btn btn-ghost btn-sm gap-2 text-base-content/70" title="Sign out">{{icon "log-out" "size-4"}}<span class="hidden md:inline">Sign out</span></button></form>
</div></header>{{end}}

{{define "toast"}}{{with .}}<div class="toast toast-end toast-bottom z-50 transition-opacity duration-300" data-autohide>
<div role="status" class="alert {{if hasPrefix . "Failed"}}alert-error{{else}}alert-success{{end}} alert-soft border shadow-lg">
{{if hasPrefix . "Failed"}}{{icon "circle-x" "size-5"}}{{else}}{{icon "circle-check" "size-5"}}{{end}}<span>{{.}}</span>
<button type="button" class="btn btn-ghost btn-xs btn-square" data-dismiss aria-label="Dismiss">{{icon "x" "size-3.5"}}</button></div></div>{{end}}{{end}}

{{define "login"}}{{template "head" "Sign in"}}<body class="min-h-screen">
<div class="pointer-events-none fixed inset-0 -z-10 bg-[radial-gradient(ellipse_at_top,color-mix(in_oklab,var(--color-primary)_14%,transparent),transparent_60%)]"></div>
<div class="absolute right-4 top-4">{{template "themeToggle"}}</div>
<main class="flex min-h-screen items-center justify-center p-4">
<div class="w-full max-w-sm">
<div class="mb-8 flex flex-col items-center gap-3 text-center">
<span class="grid size-12 place-items-center rounded-2xl bg-primary text-primary-content shadow-lg shadow-primary/30">{{icon "container" "size-6"}}</span>
<div><h1 class="text-xl font-semibold tracking-tight">gha-runners</h1><p class="text-sm text-base-content/60">Self-hosted GitHub Actions runners</p></div>
</div>
<form method="post" action="/login" class="card-panel space-y-4 p-6 shadow-xl shadow-base-content/5">
{{with .Error}}<div role="alert" class="alert alert-error alert-soft text-sm">{{icon "circle-x" "size-4"}}<span>{{.}}</span></div>{{end}}
<label class="block space-y-1.5"><span class="text-sm font-medium">Password</span>
<label class="input w-full">{{icon "lock" "size-4 opacity-50"}}<input id="pw" type="password" name="password" autocomplete="current-password" autofocus required placeholder="Instance password"></label></label>
<button class="btn btn-primary w-full" type="submit">Sign in</button>
</form>
<p class="mt-6 text-center text-xs text-base-content/50">The password is <code class="font-mono">UI_PASSWORD</code> from the controller's environment.</p>
</div></main></body></html>{{end}}

{{define "dashboard"}}{{template "head" "Dashboard"}}{{template "nav" "dashboard"}}{{$S := .S}}
<main class="mx-auto max-w-7xl space-y-6 px-4 py-6 sm:px-6 lg:py-8">
<div class="flex flex-col gap-4 lg:flex-row lg:items-end lg:justify-between">
<div class="space-y-1.5">
<h1 class="text-2xl font-semibold tracking-tight">Dashboard</h1>
<div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-sm text-base-content/60">
<span class="inline-flex items-center gap-1.5">{{icon "layers" "size-3.5"}}{{$S.ScaleSet}}{{if $S.ScaleSetID}} <span class="text-base-content/40">#{{$S.ScaleSetID}}</span>{{end}}</span>
<span class="flex flex-wrap gap-1">{{range $S.Labels}}<span class="badge badge-muted badge-sm font-mono">{{.}}</span>{{end}}</span>
</div></div>
<div class="flex flex-wrap items-center gap-2">
{{if $S.Paused}}<form method="post" action="/control/resume"><button class="btn btn-primary btn-sm gap-2" type="submit">{{icon "play" "size-4"}}Resume taking jobs</button></form>
{{else}}<form method="post" action="/control/pause"><button class="btn btn-default btn-sm gap-2" type="submit" title="Finish running jobs, take no new ones">{{icon "pause" "size-4"}}Pause</button></form>{{end}}
<form method="post" action="/control/max" class="join">
<label class="join-item flex h-8 items-center gap-1.5 border border-base-300 bg-base-100 px-3 text-xs font-medium text-base-content/70" for="max">{{icon "server" "size-4"}}Max runners</label>
<select id="max" name="max" class="select select-sm join-item w-16 border-base-300">{{range seq .Limit}}<option value="{{.}}"{{if eq . $S.MaxRunners}} selected{{end}}>{{.}}</option>{{end}}</select>
<button class="btn btn-default btn-sm join-item" type="submit">Set</button></form>
<button type="button" class="btn btn-default btn-sm gap-2" data-open="rebuild-dialog">{{icon "hammer" "size-4"}}Rebuild image</button>
</div></div>

<div id="live" hx-get="/" hx-trigger="every 5s" hx-select="#live" hx-swap="outerHTML" class="space-y-6">
{{template "banners" $S}}
{{template "stats" .}}
<div class="grid grid-cols-1 gap-6 xl:grid-cols-5">
<section class="card-panel min-w-0 xl:col-span-3">
<div class="flex items-center justify-between border-b border-base-300 px-5 py-3.5"><h2 class="flex items-center gap-2 font-semibold">{{icon "server" "size-4 text-base-content/60"}}Runners</h2>
<span class="text-sm text-base-content/60">{{len $S.Runners}} of {{$S.MaxRunners}}</span></div>
{{if $S.Runners}}<ul class="divide-y divide-base-300">
{{range $S.Runners}}<li class="flex items-center gap-4 px-5 py-3.5">
{{if not .Finishing.IsZero}}<span class="live-dot bg-base-content/30" title="Finishing"></span>
{{else if .Job}}<span class="live-dot pulse bg-success" title="Running a job"></span>
{{else}}<span class="live-dot pulse bg-info" title="Waiting for its job"></span>{{end}}
<div class="min-w-0 flex-1">
<div class="flex flex-wrap items-center gap-2"><span class="truncate font-mono text-sm font-medium">{{.Name}}</span>
{{if not .Finishing.IsZero}}<span class="badge badge-muted badge-sm">(finishing)</span>{{end}}{{if .Adopted}}<span class="badge badge-soft badge-info badge-sm" title="Started before the controller's last restart">(adopted)</span>{{end}}</div>
<div class="mt-0.5 truncate text-sm text-base-content/60">{{with .Job}}{{if .URL}}<a class="link link-hover" href="{{.URL}}" target="_blank" rel="noopener">{{.Repo}} · {{.Workflow}} · <span class="text-base-content">{{.Name}}</span></a>{{else}}{{.Repo}} · {{.Workflow}} · {{.Name}}{{end}}{{else}}{{if .Adopted}}job unknown (from before a restart){{else}}waiting for its job{{end}}{{end}}</div>
</div>
<span class="hidden text-sm text-base-content/60 sm:inline">{{ago .Started}}</span>
<a class="btn btn-ghost btn-sm gap-1.5" href="/runners/{{.Name}}/logs">{{icon "scroll-text" "size-4"}}<span class="hidden sm:inline">Logs</span></a>
</li>{{end}}</ul>
{{else}}<div class="flex flex-col items-center gap-2 px-5 py-10 text-center text-sm text-base-content/60">
<span class="grid size-10 place-items-center rounded-full bg-base-200">{{icon "zap" "size-5"}}</span>
<p>None running. Runners start when a matching job is queued{{if $S.Paused}}, once resumed{{end}}.</p></div>{{end}}
</section>

<section class="card-panel min-w-0 xl:col-span-2">
<div class="flex items-center justify-between border-b border-base-300 px-5 py-3.5"><h2 class="flex items-center gap-2 font-semibold">{{icon "box" "size-4 text-base-content/60"}}Runner image</h2>
{{with $S.SelfTest}}{{if eq .Failures 0}}<span class="badge badge-soft badge-success badge-sm gap-1">{{icon "shield-check" "size-3"}}Self-test passed</span>{{else}}<span class="badge badge-soft badge-error badge-sm gap-1">{{icon "triangle-alert" "size-3"}}{{.Failures}} failure(s)</span>{{end}}{{end}}</div>
<dl class="divide-y divide-base-300 text-sm">
<div class="flex justify-between gap-4 px-5 py-3"><dt class="text-base-content/60">Image</dt><dd class="min-w-0 truncate font-mono text-xs" title="{{$S.Image}}">{{$S.Image}}</dd></div>
<div class="flex justify-between gap-4 px-5 py-3"><dt class="text-base-content/60">Runner version</dt><dd class="font-mono">{{if $S.Update.RunnerVersion}}{{$S.Update.RunnerVersion}}{{else}}unknown{{end}}</dd></div>
<div class="flex justify-between gap-4 px-5 py-3"><dt class="text-base-content/60">Latest release</dt><dd class="font-mono">{{if $S.Update.Latest}}{{$S.Update.Latest}}{{else}}–{{end}}</dd></div>
<div class="flex justify-between gap-4 px-5 py-3"><dt class="text-base-content/60">Auto-update</dt>
<dd class="text-right">{{if $S.Update.Enabled}}{{if $S.Update.Result}}{{$S.Update.Result}}{{else}}first check pending{{end}}{{if not $S.Update.CheckedAt.IsZero}}<div class="text-xs text-base-content/50">checked {{ago $S.Update.CheckedAt}}</div>{{end}}{{else}}<span class="text-base-content/60">auto-update off</span>{{end}}</dd></div>
{{with $S.SelfTest}}<div class="flex justify-between gap-4 px-5 py-3"><dt class="text-base-content/60">Self-test</dt><dd>{{.Failures}} failure(s) in {{human .Duration}}</dd></div>{{end}}
<div class="flex justify-between gap-4 px-5 py-3"><dt class="text-base-content/60">Controller</dt><dd><span class="font-mono">{{$S.Version}}</span> <span class="text-base-content/50">· up {{human .Uptime}}</span></dd></div>
</dl></section>
</div>

{{with $S.Safeguards.Queued}}<section class="card-panel overflow-hidden">
<div class="flex items-center justify-between border-b border-base-300 px-5 py-3.5"><h2 class="flex items-center gap-2 font-semibold">{{icon "hourglass" "size-4 text-base-content/60"}}Waiting for a runner</h2>
<span class="text-sm text-base-content/60">checked {{ago $S.Safeguards.CheckedAt}}</span></div>
<div class="overflow-x-auto"><table class="table table-modern"><thead><tr><th>Waiting</th><th>Repository</th><th>Workflow</th><th>Job</th></tr></thead><tbody>
{{range .}}<tr><td class="whitespace-nowrap">{{ago .Created}}</td><td>{{.Repo}}</td><td>{{.Workflow}}</td><td><a class="link link-hover inline-flex items-center gap-1" href="{{.URL}}" target="_blank" rel="noopener">{{.Name}}{{icon "external-link" "size-3 opacity-50"}}</a></td></tr>{{end}}
</tbody></table></div></section>{{end}}

<section class="card-panel overflow-hidden">
<div class="flex items-center justify-between border-b border-base-300 px-5 py-3.5"><h2 class="flex items-center gap-2 font-semibold">{{icon "history" "size-4 text-base-content/60"}}Recent jobs</h2>
<a class="btn btn-default btn-sm" href="/history">View all</a></div>
{{template "jobs" .Recent}}
</section>
</div>
</main>

<dialog id="rebuild-dialog" class="modal"><div class="modal-box">
<h3 class="flex items-center gap-2 text-lg font-semibold">{{icon "hammer" "size-5"}}Rebuild the runner image?</h3>
<p class="py-3 text-sm text-base-content/70">The controller builds a fresh image and self-tests it. Runners switch to it only if the self-test passes; running jobs are not interrupted.</p>
<div class="modal-action"><form method="dialog"><button class="btn btn-ghost">Cancel</button></form>
<form method="post" action="/control/rebuild"><button class="btn btn-primary" type="submit">Rebuild runner image</button></form></div>
</div><form method="dialog" class="modal-backdrop"><button>close</button></form></dialog>
{{template "toast" .Msg}}
</body></html>{{end}}

{{define "banners"}}
{{if $.Problem}}<div role="alert" class="alert alert-error alert-soft border">{{icon "circle-x" "size-5"}}<div><div class="font-medium">Controller {{$.Phase}}</div><div class="text-sm">{{$.Problem}}</div></div></div>{{end}}
{{if $.Paused}}<div role="alert" class="alert alert-warning alert-soft border">{{icon "circle-pause" "size-5"}}<div><div class="font-medium">Paused</div><div class="text-sm">No new jobs are taken; running jobs finish.</div></div></div>{{end}}
{{with $.Safeguards}}{{if .DiskLow}}<div role="alert" class="alert alert-error alert-soft border">{{icon "hard-drive" "size-5"}}<div><div class="font-medium">Disk low: {{gib .DiskFree}} free</div><div class="text-sm">No new runners start until free space is above {{gib .MinFreeDisk}}; jobs wait in the queue.</div></div></div>{{end}}
{{if .Stuck}}<div role="alert" class="alert alert-warning alert-soft border">{{icon "triangle-alert" "size-5"}}<div><div class="font-medium">{{.Stuck}} job(s) waiting over {{human .StuckAfter}}</div><div class="text-sm">See "Waiting for a runner" below.</div></div></div>{{end}}
{{if .CheckError}}<div role="alert" class="alert alert-warning alert-soft border">{{icon "triangle-alert" "size-5"}}<div><div class="font-medium">Queue check failed</div><div class="text-sm">{{.CheckError}}</div></div></div>{{end}}{{end}}
{{with $.SelfTest}}{{if ne .Failures 0}}<div role="alert" class="alert alert-error alert-soft border items-start">{{icon "triangle-alert" "size-5"}}<div class="min-w-0 flex-1"><div class="font-medium">Image self-test: {{.Failures}} failure(s)</div>
<pre class="mt-2 max-h-64 overflow-auto rounded-lg bg-base-100 p-3 font-mono text-xs whitespace-pre-wrap">{{.Output}}</pre></div></div>{{end}}{{end}}
{{end}}

{{define "stats"}}{{$S := .S}}<div class="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
<div class="card-panel p-5"><div class="stat-label">{{icon "activity" "size-4"}}Status</div>
<div class="mt-3 flex items-center gap-2.5">
{{if and (eq $S.Phase "running") (not $S.Paused)}}<span class="live-dot pulse bg-success"></span>{{else if eq $S.Phase "stopped"}}<span class="live-dot bg-error"></span>{{else}}<span class="live-dot pulse bg-warning"></span>{{end}}
<span class="text-2xl font-semibold capitalize tracking-tight">{{$S.Phase}}</span>{{if $S.Paused}}<span class="badge badge-soft badge-warning">paused (no new jobs)</span>{{end}}</div>
<div class="mt-1 text-sm text-base-content/60">up {{human .Uptime}} · {{$S.Stats.TotalRegisteredRunners}} registered on GitHub</div></div>

<div class="card-panel p-5"><div class="stat-label">{{icon "server" "size-4"}}Runners busy</div>
<div class="mt-3 flex items-baseline gap-1.5"><span class="text-2xl font-semibold tabular-nums tracking-tight">{{.Busy}}</span><span class="text-base-content/50">/ {{$S.MaxRunners}} max</span></div>
<progress class="progress progress-primary mt-3 h-1.5" value="{{pct .Busy $S.MaxRunners}}" max="100"></progress>
<div class="mt-2 text-sm text-base-content/60">{{len $S.Runners}} container(s) · {{$S.Stats.TotalRunningJobs}} job(s) running</div></div>

<div class="card-panel p-5"><div class="stat-label">{{icon "hourglass" "size-4"}}Queue</div>
<div class="mt-3 flex items-baseline gap-1.5"><span class="text-2xl font-semibold tabular-nums tracking-tight">{{len $S.Safeguards.Queued}}</span><span class="text-base-content/50">waiting</span>
{{if $S.Safeguards.Stuck}}<span class="badge badge-soft badge-warning badge-sm ml-1">{{$S.Safeguards.Stuck}} stuck</span>{{end}}</div>
<div class="mt-2 text-sm text-base-content/60">GitHub: {{$S.Stats.TotalAvailableJobs}} available · {{$S.Stats.TotalAssignedJobs}} assigned</div>
<div class="text-sm text-base-content/60">{{if .Day.QueueN}}median pickup <span class="font-medium text-base-content">{{human .Day.MedianQueue}}</span> (24 h){{else}}no pickup times in the last 24 h{{end}}</div></div>

<div class="card-panel p-5"><div class="stat-label">{{icon "hard-drive" "size-4"}}Disk free</div>
<div class="mt-3 flex items-baseline gap-2"><span class="text-2xl font-semibold tabular-nums tracking-tight {{if $S.Safeguards.DiskLow}}text-error{{end}}">{{gib $S.Safeguards.DiskFree}}</span>
{{if $S.Safeguards.DiskLow}}<span class="badge badge-soft badge-error badge-sm">disk low</span>{{else if ge $S.Safeguards.DiskFree 0}}<span class="badge badge-soft badge-success badge-sm">OK</span>{{end}}</div>
<div class="mt-2 text-sm text-base-content/60">runners start above {{gib $S.Safeguards.MinFreeDisk}}</div></div>
</div>

<div class="card-panel grid grid-cols-2 divide-base-300 sm:grid-cols-4 sm:divide-x">
<div class="px-5 py-4"><div class="stat-label">Jobs (24 h)</div><div class="mt-1 text-xl font-semibold tabular-nums">{{.Day.Total}}</div></div>
<div class="px-5 py-4"><div class="stat-label">Success rate</div><div class="mt-1 flex items-baseline gap-2 text-xl font-semibold tabular-nums">{{if .Day.Total}}{{.Day.SuccessPct}}%{{else}}–{{end}}
{{if .Day.Failed}}<span class="text-sm font-normal text-error">{{.Day.Failed}} failed</span>{{end}}</div></div>
<div class="px-5 py-4"><div class="stat-label">Median run time</div><div class="mt-1 text-xl font-semibold tabular-nums">{{if .Day.Total}}{{human .Day.MedianRun}}{{else}}–{{end}}</div></div>
<div class="px-5 py-4"><div class="stat-label">Runner minutes</div><div class="mt-1 text-xl font-semibold tabular-nums">{{.Day.RunnerMinutes}}</div></div>
</div>{{end}}

{{define "jobs"}}{{if .}}<div class="overflow-x-auto"><table class="table table-modern" id="jobs-table"><thead><tr><th>Result</th><th>Job</th><th class="hidden md:table-cell">Repository</th><th>Queued</th><th>Ran</th><th>Finished</th></tr></thead><tbody>
{{range .}}<tr data-search="{{lower .Repo}} {{lower .Workflow}} {{lower .Name}} {{lower .Runner}}" data-result="{{result .Result}}">
<td>{{$r := result .Result}}<span class="badge badge-soft badge-sm gap-1 capitalize {{if eq $r "succeeded"}}badge-success{{else if eq $r "canceled"}}badge-muted{{else}}badge-error{{end}}">{{if eq $r "succeeded"}}{{icon "circle-check" "size-3"}}{{else if eq $r "canceled"}}{{icon "circle-slash" "size-3"}}{{else}}{{icon "circle-x" "size-3"}}{{end}}{{.Result}}</span></td>
<td class="max-w-xs"><div class="truncate font-medium">{{if .URL}}<a class="link link-hover" href="{{.URL}}" target="_blank" rel="noopener">{{.Name}}</a>{{else}}{{.Name}}{{end}}</div><div class="truncate text-xs text-base-content/60">{{.Workflow}}<span class="md:hidden"> · {{.Repo}}</span></div></td>
<td class="hidden whitespace-nowrap text-base-content/70 md:table-cell">{{.Repo}}</td>
<td class="whitespace-nowrap tabular-nums">{{dur .Queued .Assigned}}</td><td class="whitespace-nowrap tabular-nums">{{dur .Assigned .Finished}}</td>
<td class="whitespace-nowrap text-base-content/60">{{ago .Finished}}</td></tr>{{end}}
</tbody></table></div>{{else}}<div class="flex flex-col items-center gap-2 px-5 py-10 text-center text-sm text-base-content/60">
<span class="grid size-10 place-items-center rounded-full bg-base-200">{{icon "history" "size-5"}}</span><p>No jobs yet.</p></div>{{end}}{{end}}

{{define "history"}}{{template "head" "History"}}{{template "nav" "history"}}
<main class="mx-auto max-w-7xl space-y-6 px-4 py-6 sm:px-6 lg:py-8">
<div><h1 class="text-2xl font-semibold tracking-tight">Job history</h1>
<p class="mt-1 text-sm text-base-content/60">The last {{len .Jobs}} jobs, kept across restarts.</p></div>
<div class="grid grid-cols-2 gap-4 lg:grid-cols-4">
<div class="card-panel p-5"><div class="stat-label">Jobs</div><div class="mt-2 text-2xl font-semibold tabular-nums">{{len .Jobs}}</div></div>
<div class="card-panel p-5"><div class="stat-label text-success">{{icon "circle-check" "size-4"}}Succeeded</div><div class="mt-2 text-2xl font-semibold tabular-nums">{{.OK}} succeeded</div></div>
<div class="card-panel p-5"><div class="stat-label text-error">{{icon "circle-x" "size-4"}}Failed</div><div class="mt-2 text-2xl font-semibold tabular-nums">{{.Failed}} failed</div></div>
<div class="card-panel p-5"><div class="stat-label">{{icon "circle-slash" "size-4"}}Canceled</div><div class="mt-2 text-2xl font-semibold tabular-nums">{{.Canceled}}</div></div>
</div>
<section class="card-panel overflow-hidden">
<div class="flex flex-col gap-3 border-b border-base-300 px-5 py-3.5 sm:flex-row sm:items-center">
<label class="input input-sm w-full sm:max-w-xs">{{icon "search" "size-4 opacity-50"}}<input type="search" placeholder="Filter by repo, workflow, job…" data-filter="jobs-table" aria-label="Filter jobs"></label>
<select class="select select-sm w-full sm:w-40" data-filter-result="jobs-table" aria-label="Result"><option value="">All results</option><option value="succeeded">Succeeded</option><option value="failed">Failed</option><option value="canceled">Canceled</option></select>
<span class="text-sm text-base-content/60 sm:ml-auto"><span data-filter-count="jobs-table">{{len .Jobs}}</span> shown</span></div>
{{template "jobs" .Jobs}}
<p class="px-5 py-8 text-center text-sm text-base-content/60" data-filter-empty="jobs-table" hidden>No jobs match.</p>
</section>
</main></body></html>{{end}}

{{define "software"}}{{template "head" "Software"}}{{template "nav" "software"}}
<main class="mx-auto max-w-7xl space-y-6 px-4 py-6 sm:px-6 lg:py-8">
<div><h1 class="text-2xl font-semibold tracking-tight">Runner image software</h1>
<p class="mt-1 truncate font-mono text-sm text-base-content/60">{{.Image}}</p></div>
{{with .Error}}<div role="alert" class="alert alert-error alert-soft border">{{icon "circle-x" "size-5"}}<span>{{.}}</span></div>{{end}}
{{if .Rows}}<section class="card-panel overflow-hidden">
<div class="flex items-center gap-3 border-b border-base-300 px-5 py-3.5">
<label class="input input-sm w-full sm:max-w-xs">{{icon "search" "size-4 opacity-50"}}<input type="search" placeholder="Filter tools…" data-filter="sw-table" aria-label="Filter tools"></label>
<span class="ml-auto whitespace-nowrap text-sm text-base-content/60"><span data-filter-count="sw-table">{{len .Rows}}</span> tools</span></div>
<div class="overflow-x-auto"><table class="table table-modern" id="sw-table"><thead><tr><th>Tool</th><th>Version</th></tr></thead><tbody>
{{range .Rows}}<tr data-search="{{range .}}{{lower .}} {{end}}">{{range $i, $c := .}}<td class="{{if $i}}font-mono text-sm text-base-content/80{{else}}font-medium{{end}}">{{$c}}</td>{{end}}</tr>{{end}}
</tbody></table></div>
<p class="px-5 py-8 text-center text-sm text-base-content/60" data-filter-empty="sw-table" hidden>No tools match.</p>
</section>{{end}}
</main></body></html>{{end}}

{{define "logs"}}{{template "head" .Name}}{{template "nav" ""}}
<main class="mx-auto flex max-w-7xl flex-col gap-4 px-4 py-6 sm:px-6 lg:py-8">
<div class="flex flex-wrap items-end justify-between gap-3"><div>
<a href="/" class="mb-2 inline-flex items-center gap-1.5 text-sm text-base-content/60 hover:text-base-content">{{icon "arrow-left" "size-4"}}Dashboard</a>
<h1 class="flex items-center gap-2 text-2xl font-semibold tracking-tight">Runner <span class="font-mono">{{.Name}}</span></h1>
<p class="mt-1 text-sm text-base-content/60">Last 500 lines of the runner container's output; step logs are on GitHub.</p></div>
<span class="inline-flex items-center gap-2 text-sm text-base-content/60"><span class="live-dot pulse bg-success"></span>Live · refreshes every 5 s</span></div>
{{with .Error}}<div role="alert" class="alert alert-error alert-soft border">{{icon "circle-x" "size-5"}}<span>{{.}}</span></div>{{else}}
<div class="overflow-hidden rounded-box border border-base-300 bg-neutral shadow-sm">
<div class="flex items-center gap-1.5 border-b border-white/10 px-4 py-2.5"><span class="size-2.5 rounded-full bg-error/80"></span><span class="size-2.5 rounded-full bg-warning/80"></span><span class="size-2.5 rounded-full bg-success/80"></span>
<span class="ml-3 font-mono text-xs text-neutral-content/60">{{.Name}}</span></div>
<div id="log-box" class="h-[70vh] overflow-auto" hx-get="/runners/{{.Name}}/logs" hx-trigger="every 5s" hx-select="#log-text" hx-target="#log-text" hx-swap="outerHTML">
<pre id="log-text" class="p-4 font-mono text-xs leading-relaxed whitespace-pre-wrap text-neutral-content/90">{{.Logs}}</pre></div></div>{{end}}
</main></body></html>{{end}}
`))
