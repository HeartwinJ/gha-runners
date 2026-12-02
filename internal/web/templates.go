package web

import (
	"html/template"
)

var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"icon": func(name, class string) template.HTML {
		p, ok := iconPaths[name]
		if !ok {
			panic("unknown icon " + name + " (add it to internal/web/ui/build.mjs)")
		}
		return template.HTML(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" class="` +
			template.HTMLEscapeString("shrink-0 "+class) + `">` + p + `</svg>`)
	},
	"asset": assetURL,
}).Parse(`
{{define "head"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.}}{{if .}} · {{end}}gha-runners</title>
<link rel="icon" href="{{asset "favicon.svg"}}" type="image/svg+xml">
<link rel="preload" href="/static/inter.woff2" as="font" type="font/woff2" crossorigin>
<link rel="stylesheet" href="{{asset "app.css"}}">
<script src="{{asset "theme.js"}}"></script>
</head>{{end}}

{{define "themeToggle"}}<button type="button" class="btn btn-ghost btn-sm btn-square" data-theme-toggle title="Theme" aria-label="Switch theme">
<span data-theme-icon="system">{{icon "monitor" "size-4"}}</span><span data-theme-icon="light" hidden>{{icon "sun" "size-4"}}</span><span data-theme-icon="dark" hidden>{{icon "moon" "size-4"}}</span>
</button>{{end}}

{{define "login"}}{{template "head" "Sign in"}}<body class="min-h-screen">
<div class="absolute right-4 top-4">{{template "themeToggle"}}</div>
<main class="flex min-h-screen items-center justify-center p-4">
<div class="w-full max-w-sm">
<div class="mb-6 flex flex-col items-center gap-3 text-center">
<span class="grid size-11 place-items-center rounded-xl bg-primary text-primary-content">{{icon "container" "size-6"}}</span>
<div><h1 class="text-lg font-semibold tracking-tight">gha-runners</h1><p class="text-sm text-base-content/60">Self-hosted GitHub Actions runners</p></div>
</div>
<form method="post" action="/login" class="card-panel space-y-4 p-5">
{{with .Error}}<div role="alert" class="alert alert-error alert-soft text-sm">{{icon "circle-x" "size-4"}}<span>{{.}}</span></div>{{end}}
<label class="block space-y-1.5"><span class="text-sm font-medium">Password</span>
<label class="input w-full">{{icon "lock" "size-4 opacity-50"}}<input id="pw" type="password" name="password" autocomplete="current-password" autofocus required placeholder="Instance password"></label></label>
<button class="btn btn-primary w-full" type="submit">Sign in</button>
</form>
<p class="mt-5 text-center text-xs text-base-content/50">The password is <code class="font-mono">UI_PASSWORD</code> from the controller's environment.</p>
</div></main></body></html>{{end}}

{{define "app"}}{{template "head" ""}}<body class="min-h-screen">
<div id="app"><div class="flex min-h-screen items-center justify-center text-sm text-base-content/60">
<span class="loading loading-spinner loading-sm mr-2"></span>Connecting…</div></div>
<noscript><p class="p-6 text-center">The gha-runners UI needs JavaScript; the JSON API is at <a class="link" href="/api/status">/api/status</a>.</p></noscript>
<script type="module" src="{{asset "app.js"}}"></script>
</body></html>{{end}}
`))
