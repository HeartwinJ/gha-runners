// gha-runners web UI: one page rendered with Preact + htm (no build step) from the live state
// stream (/events, Server-Sent Events). Every part of the page is drawn from the same frame, so
// the parts always agree; durations tick locally against the server's clock.
//
// Tailwind scans this file for class names: write classes out in full, never build them from parts.
import { html, render, useState, useEffect, useRef, useMemo } from "./preact.js";
import icons from "./icons.js";

// ---- time and formatting

let offset = 0; // server clock minus browser clock, from the last frame
let frozen = null; // while the stream is down: the last frame's time, so durations stop instead of guessing
const now = () => frozen ?? Date.now() + offset;

// T parses a timestamp from the server; Go's zero time ("0001-01-01...") means "unset".
const T = (s) => {
  if (!s) return null;
  const ms = Date.parse(s);
  return Number.isFinite(ms) && ms > 0 ? ms : null;
};

function human(sec) {
  sec = Math.max(0, Math.round(sec));
  if (sec < 60) return `${sec}s`;
  if (sec < 3600) return sec % 60 ? `${Math.floor(sec / 60)}m ${sec % 60}s` : `${sec / 60}m`;
  if (sec < 86400) {
    const h = Math.floor(sec / 3600), m = Math.floor((sec % 3600) / 60);
    return m ? `${h}h ${m}m` : `${h}h`;
  }
  const d = Math.floor(sec / 86400), h = Math.floor((sec % 86400) / 3600);
  return h ? `${d}d ${h}h` : `${d}d`;
}

const fullTime = (ms) => new Date(ms).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "medium" });
const sameDay = (a, b) => new Date(a).toDateString() === new Date(b).toDateString();
const clock = (ms, seconds = false) => {
  const d = new Date(ms);
  const time = d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", ...(seconds ? { second: "2-digit" } : {}) });
  return sameDay(ms, now()) ? time : `${d.toLocaleDateString(undefined, { month: "short", day: "numeric" })} ${time}`;
};
const gib = (b) => (b < 0 ? "unknown" : `${(b / 2 ** 30).toFixed(1)} GiB`);
const span = (a, b) => (T(a) && T(b) ? human((T(b) - T(a)) / 1000) : "–");

// Components that show a running duration re-render themselves once a second (not the whole page).
const tickers = new Set();
setInterval(() => tickers.forEach((f) => f()), 1000);
function useTick() {
  const [, set] = useState(0);
  useEffect(() => {
    const f = () => set((n) => n + 1);
    tickers.add(f);
    return () => tickers.delete(f);
  }, []);
  return now();
}

function Ago({ t, suffix = " ago", empty = "never" }) {
  const n = useTick();
  const ms = T(t);
  if (!ms) return empty;
  const s = (n - ms) / 1000;
  return html`<time datetime=${t} title=${fullTime(ms)}>${s < 5 ? "just now" : human(s) + suffix}</time>`;
}

function Elapsed({ t }) {
  const n = useTick();
  const ms = T(t);
  if (!ms) return "–";
  return html`<span class="tabular-nums" title=${"since " + fullTime(ms)}>${human((n - ms) / 1000)}</span>`;
}

// ---- small pieces

function Icon({ name, cls = "size-4" }) {
  return html`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor"
    stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" class=${"shrink-0 " + cls}
    dangerouslySetInnerHTML=${{ __html: icons[name] || "" }}></svg>`;
}

const go = (e, href) => {
  if (e.metaKey || e.ctrlKey || e.shiftKey || e.button) return;
  e.preventDefault();
  if (location.pathname !== href) history.pushState(null, "", href);
  dispatchEvent(new PopStateEvent("popstate"));
};
const Link = ({ href, cls, children, title }) =>
  html`<a href=${href} class=${cls} title=${title} onClick=${(e) => go(e, href)}>${children}</a>`;
const Ext = ({ href, cls = "link link-hover", children }) =>
  href ? html`<a class=${cls} href=${href} target="_blank" rel="noopener">${children}</a>` : children;

const LEVEL = {
  ok: { pill: "badge-success", text: "text-success", icon: "circle-check", alert: "alert-success" },
  info: { pill: "badge-info", text: "text-info", icon: "info", alert: "alert-info" },
  warn: { pill: "badge-warning", text: "text-warning", icon: "triangle-alert", alert: "alert-warning" },
  error: { pill: "badge-error", text: "text-error", icon: "circle-x", alert: "alert-error" },
};

const RESULT = {
  succeeded: { cls: "badge-success", icon: "circle-check" },
  failed: { cls: "badge-error", icon: "circle-x" },
  canceled: { cls: "badge-muted", icon: "circle-slash" },
  unknown: { cls: "badge-muted", icon: "circle-help" },
};
const resultClass = (r) =>
  r === "succeeded" ? "succeeded" : r === "canceled" || r === "skipped" ? "canceled" : !r ? "unknown" : "failed";

function ResultBadge({ result }) {
  const c = RESULT[resultClass(result)];
  return html`<span class=${"badge badge-soft badge-sm gap-1 " + c.cls} title=${result || "unknown"}><${Icon} name=${c.icon} cls="size-3" />
    <span class="hidden sm:inline">${result || "unknown"}</span></span>`;
}

const STATE = {
  running: { dot: "bg-success", pulse: true, label: "running" },
  starting: { dot: "bg-info", pulse: true, label: "starting" },
  idle: { dot: "bg-base-content/40", pulse: false, label: "idle" },
  finishing: { dot: "bg-base-content/30", pulse: false, label: "finishing" },
  waiting: { dot: "bg-warning", pulse: false, label: "waiting" },
};
function StateLabel({ state, long }) {
  const s = STATE[state];
  return html`<span class="inline-flex items-center gap-2 whitespace-nowrap">
    <span class=${"live-dot " + s.dot + (s.pulse ? " pulse" : "")}></span>${s.label}
    ${long && html`<span class="badge badge-soft badge-warning badge-xs">long</span>`}</span>`;
}

// Panel: on lg screens the page doesn't scroll; the body between the header (and the optional
// fixed top and foot) scrolls instead, once the layout gives the panel less height than it wants.
const Panel = ({ title, icon, right, top, foot, children, cls = "" }) => html`
  <section class=${"card-panel flex min-w-0 flex-col overflow-hidden " + cls}>
    <header class="flex min-h-10 shrink-0 flex-wrap items-center gap-2 border-b border-base-300 px-3 py-1.5">
      <h2 class="flex items-center gap-2 text-sm font-semibold"><${Icon} name=${icon} cls="size-4 text-base-content/60" />${title}</h2>
      ${right && html`<div class="ml-auto flex flex-wrap items-center gap-2 text-xs text-base-content/60">${right}</div>`}
    </header>
    ${top}
    <div class="min-h-0 flex-1 overflow-auto">${children}</div>
    ${foot}
  </section>`;

// ---- live connection

function connect(setD) {
  let es, retry, closed = false;
  const open = () => {
    es = new EventSource("/events");
    es.addEventListener("state", (e) => {
      const f = JSON.parse(e.data);
      offset = Date.parse(f.now) - Date.now();
      frozen = null;
      setD((d) => {
        const jobs = f.reset ? f.jobs || [] : f.jobs ? f.jobs.concat(d.jobs) : d.jobs;
        const events = f.reset ? f.events || [] : f.events ? f.events.concat(d.events) : d.events;
        return { ...d, conn: "open", lostAt: 0, st: f.state, at: Date.parse(f.now), jobs: jobs.slice(0, 1000),
          events: events.slice(0, 1000), allJobs: f.reset ? false : d.allJobs };
      });
    });
    es.addEventListener("expired", () => location.assign("/login"));
    es.onerror = () => {
      setD((d) => {
        if (d.conn === "lost") return d;
        if (d.at) frozen = d.at;
        return { ...d, conn: "lost", lostAt: Date.now() };
      });
      if (es.readyState === EventSource.CLOSED) {
        // Refused rather than dropped (the browser won't retry): signed out, or the server is restarting.
        es.close();
        fetch("/api/session", { cache: "no-store" })
          .then((r) => { if (r.status === 401) location.assign("/login"); })
          .catch(() => {})
          .finally(() => { if (!closed) retry = setTimeout(open, 3000); });
      }
    };
  };
  open();
  return () => { closed = true; clearTimeout(retry); es && es.close(); };
}

async function post(action, body) {
  try {
    const r = await fetch("/control/" + action, { method: "POST", headers: { Accept: "application/json" },
      body: new URLSearchParams(body || {}) });
    if (r.status === 401) { location.assign("/login"); return null; }
    return await r.json().catch(() => ({ ok: false, message: `Failed (HTTP ${r.status})` }));
  } catch {
    return { ok: false, message: "Could not reach the controller." };
  }
}

// ---- app

const route = () => {
  const m = location.pathname.match(/^\/runners\/([^/]+)\/logs$/);
  if (m) return { page: "logs", name: decodeURIComponent(m[1]) };
  return { page: location.pathname === "/image" ? "image" : "overview" };
};

function App() {
  const [r, setR] = useState(route());
  const [d, setD] = useState({ conn: "connecting", lostAt: 0, st: null, at: 0, jobs: [], events: [], allJobs: false });
  const [toast, setToast] = useState(null);
  const [busy, setBusy] = useState({});

  useEffect(() => {
    const on = () => setR(route());
    addEventListener("popstate", on);
    return () => removeEventListener("popstate", on);
  }, []);
  useEffect(() => connect(setD), []);
  useEffect(() => {
    if (!toast) return;
    const t = setTimeout(() => setToast(null), 6000);
    return () => clearTimeout(t);
  }, [toast]);
  useEffect(() => {
    if (!d.st) return;
    const c = d.st.capacity;
    document.title = `${d.st.health.title} · ${c.running} running · gha-runners`;
  }, [d.st]);

  const act = async (action, body) => {
    setBusy((b) => ({ ...b, [action]: true }));
    const res = await post(action, body);
    setBusy((b) => ({ ...b, [action]: false }));
    if (res) setToast({ ...res, id: Date.now() });
  };
  const loadAll = async () => {
    const r = await fetch("/api/jobs", { cache: "no-store" });
    if (!r.ok) return;
    const all = await r.json();
    setD((d) => {
      const top = all.length ? all[0].Seq : 0; // jobs that arrived on the stream meanwhile stay on top
      return { ...d, allJobs: true, jobs: d.jobs.filter((j) => j.Seq > top).concat(all) };
    });
  };

  if (!d.st) {
    return html`<div class="flex min-h-screen items-center justify-center gap-2 text-sm text-base-content/60">
      ${d.conn === "lost" ? html`<${Icon} name="wifi-off" /> Can't reach the controller; retrying…`
        : html`<span class="loading loading-spinner loading-sm"></span> Connecting…`}</div>`;
  }
  const st = d.st;
  return html`<div class="flex min-h-screen flex-col lg:h-dvh lg:min-h-0 lg:overflow-hidden">
    <${Header} r=${r} st=${st} />
    <${StatusStrip} st=${st} act=${act} busy=${busy} lost=${d.conn === "lost"} />
    <${Lost} d=${d} />
    <main class=${"p-3 transition-opacity lg:flex lg:min-h-0 lg:flex-1 lg:flex-col " + (d.conn === "lost" ? "opacity-60" : "")}>
      ${r.page === "overview" && html`<${Overview} d=${d} act=${act} busy=${busy} loadAll=${loadAll} />`}
      ${r.page === "image" && html`<${ImagePage} st=${st} act=${act} busy=${busy} />`}
      ${r.page === "logs" && html`<${LogsPage} name=${r.name} st=${st} />`}
    </main>
    ${toast && html`<div class="toast toast-end toast-bottom z-50">
      <div role="status" class=${"alert alert-soft border py-2 text-sm shadow-lg " + (toast.ok ? "alert-success" : "alert-error")}>
        <${Icon} name=${toast.ok ? "circle-check" : "circle-x"} /><span>${toast.message}</span>
        <button type="button" class="btn btn-ghost btn-xs btn-square" aria-label="Dismiss" onClick=${() => setToast(null)}><${Icon} name="x" cls="size-3.5" /></button>
      </div></div>`}</div>`;
}

function ThemeToggle() {
  const [t, setT] = useState(window.ghaTheme ? window.ghaTheme.get() : "system");
  const icon = { system: "monitor", light: "sun", dark: "moon" }[t];
  return html`<button type="button" class="btn btn-ghost btn-sm btn-square" title=${"Theme: " + t} aria-label="Switch theme"
    onClick=${() => setT(window.ghaTheme.next())}><${Icon} name=${icon} /></button>`;
}

function Header({ r, st }) {
  const tab = (href, page, icon, label) => html`<${Link} href=${href}
    cls=${"btn btn-ghost btn-sm gap-2 font-medium " + (r.page === page ? "bg-base-200 text-base-content" : "text-base-content/70")}>
    <${Icon} name=${icon} /><span class="hidden sm:inline">${label}</span></${Link}>`;
  return html`<header class="sticky top-0 z-30 shrink-0 border-b border-base-300 bg-base-100">
    <div class="flex h-12 items-center gap-2 px-3">
      <${Link} href="/" cls="mr-1 flex shrink-0 items-center gap-2 font-semibold tracking-tight">
        <span class="grid size-7 place-items-center rounded-lg bg-primary text-primary-content"><${Icon} name="container" /></span>
        <span class="hidden md:inline">gha-runners</span></${Link}>
      <nav class="flex min-w-0 flex-1 items-center gap-1" aria-label="Main">
        ${tab("/", "overview", "layout-dashboard", "Overview")}${tab("/image", "image", "box", "Runner image")}
      </nav>
      <span class="hidden items-center gap-1.5 font-mono text-xs text-base-content/50 lg:flex" title="Scale set">
        <${Icon} name="layers" cls="size-3.5" />${st.controller.scaleSet}</span>
      <${ThemeToggle} />
      <form method="post" action="/logout"><button type="submit" class="btn btn-ghost btn-sm gap-2 text-base-content/70" title="Sign out">
        <${Icon} name="log-out" /><span class="hidden lg:inline">Sign out</span></button></form>
    </div></header>`;
}

// StatusStrip is the one-line answer to "is it OK and what is it doing", with the controls.
function StatusStrip({ st, act, busy, lost }) {
  const c = st.capacity, q = st.queue;
  const h = lost ? { level: "unknown", title: "No live data", reasons: st.health.reasons } : st.health;
  const L = lost ? { pill: "badge-muted", icon: "wifi-off" } : LEVEL[h.level];
  const parts = [c.starting && `${c.starting} starting`, c.idle && `${c.idle} idle`, c.finishing && `${c.finishing} finishing`].filter(Boolean);
  const range = Array.from({ length: c.max }, (_, i) => i + 1);
  return html`<div class="shrink-0 border-b border-base-300 bg-base-100">
    <div class=${"flex flex-wrap items-center gap-x-5 gap-y-2 px-3 py-2 text-sm " + (lost ? "[&>span]:opacity-60" : "")}>
      <span class=${"badge badge-soft gap-1.5 font-medium " + L.pill}><${Icon} name=${L.icon} cls="size-3.5" />${h.title}
        ${h.reasons.length > 1 && html`<span class="opacity-70">+${h.reasons.length - 1}</span>`}</span>
      <span title="Runners counted by this controller">
        <span class="text-base-content/60">Runners</span> <b class="tabular-nums">${c.running}</b> running${parts.length ? " · " + parts.join(" · ") : ""}
        <span class="text-base-content/60"> of ${c.limit}${c.paused ? " (paused)" : ""}</span></span>
      <span title="Jobs matching the scale set's labels that wait for a runner, from GitHub's API">
        <span class="text-base-content/60">Waiting</span> <b class="tabular-nums">${q.enabled ? q.jobs.length : "–"}</b>
        ${q.stuck > 0 && html` <span class="badge badge-soft badge-warning badge-xs">${q.stuck} long</span>`}
        <span class="text-xs text-base-content/50"> · checked <${Ago} t=${q.checkedAt} /></span></span>
      <span><span class="text-base-content/60">Disk</span> <b class=${"tabular-nums " + (st.disk.low ? "text-error" : "")}>${gib(st.disk.free)}</b> free</span>
      <div class="ml-auto flex items-center gap-2">
        ${c.paused
          ? html`<button class="btn btn-primary btn-sm" disabled=${busy.resume} onClick=${() => act("resume")}><${Icon} name="play" />Resume</button>`
          : html`<button class="btn btn-default btn-sm" disabled=${busy.pause} title="Finish running jobs, take no new ones" onClick=${() => act("pause")}><${Icon} name="pause" />Pause</button>`}
        <label class="flex items-center gap-1.5 text-xs text-base-content/70" title="Most runners at a time">Max
          <select class="select select-sm w-auto" disabled=${busy.max} value=${String(c.override ? c.limit : 0)}
            onChange=${(e) => act("max", { max: e.target.value })}>
            <option value="0">default (${c.default})</option>
            ${range.map((n) => html`<option value=${String(n)}>${n}</option>`)}
          </select></label>
      </div>
    </div>
    ${h.reasons.length > 0 && html`<ul class=${"border-t border-base-300 " + (lost ? "opacity-60" : "")}>
      ${h.reasons.map((x) => html`<li class=${"flex items-start gap-2 px-3 py-1.5 text-sm " + LEVEL[x.level].text}>
        <${Icon} name=${LEVEL[x.level].icon} cls="mt-0.5 size-4" />
        <span><b class="font-medium">${x.title}</b>${x.detail && html`<span class="text-base-content/70"> — ${x.detail}</span>`}</span></li>`)}
    </ul>`}
  </div>`;
}

function Lost({ d }) {
  useTick();
  const n = Date.now() + offset; // real time: now() is frozen while the stream is down
  if (d.conn !== "lost" || Date.now() - d.lostAt < 2000) return null;
  return html`<div role="alert" class="flex shrink-0 items-center gap-2 border-b border-warning/40 bg-warning/15 px-3 py-1.5 text-sm">
    <${Icon} name="wifi-off" /><b class="font-medium">Live updates stopped</b>
    <span class="text-base-content/70">— reconnecting. Everything below is as of ${clock(d.at, true)} (${human((n - d.at) / 1000)} ago).</span></div>`;
}

// ---- overview

function Overview({ d, act, busy, loadAll }) {
  const st = d.st;
  return html`<div class="grid grid-cols-1 gap-3 lg:min-h-0 lg:flex-1 lg:grid-cols-[minmax(0,1fr)_22rem] lg:grid-rows-[minmax(0,1fr)] 2xl:grid-cols-[minmax(0,1fr)_26rem]">
    <div class="flex min-w-0 flex-col gap-3 lg:min-h-0 lg:overflow-y-auto">
      <${NowPanel} st=${st} />
      <${History} d=${d} loadAll=${loadAll} />
    </div>
    <div class="flex min-w-0 flex-col gap-3 lg:min-h-0 lg:overflow-y-auto">
      <${ImageCard} st=${st} act=${act} busy=${busy} cls="shrink-0" />
      <${SystemCard} st=${st} />
      <${Activity} events=${d.events} />
    </div>
  </div>`;
}

const order = { running: 0, starting: 1, idle: 2, finishing: 3 };

function NowPanel({ st }) {
  const runners = [...st.runners].sort((a, b) => order[a.state] - order[b.state] || T(a.since) - T(b.since));
  const waiting = st.queue.jobs;
  const job = (j) => html`<div class="min-w-0"><div class="truncate"><${Ext} href=${j.url || j.URL}><b class="font-medium">${j.name || j.Name}</b></${Ext}></div>
    <div class="truncate text-xs text-base-content/60">${j.repo || j.Repo} · ${j.workflow || j.Workflow}</div></div>`;
  const foot = (waiting.length > 0 || st.queue.error) && html`<p class="shrink-0 border-t lg:max-h-24 lg:overflow-y-auto border-base-300 px-3 py-1.5 text-xs text-base-content/50">
      Waiting jobs come from GitHub's API, checked <${Ago} t=${st.queue.checkedAt} /> (again when jobs start or finish).
      ${st.capacity.starting > 0 && " Starting runners take waiting jobs once they are ready."}
      ${st.queue.error && html`<span class="text-warning"> Last check failed: ${st.queue.error}</span>`}</p>`;
  return html`<${Panel} title="Now" icon="activity" cls="shrink-0 lg:max-h-[50%]" foot=${foot}
    right=${html`<span>${st.capacity.running} running · ${waiting.length} waiting</span>`}>
    ${runners.length + waiting.length === 0
      ? html`<p class="px-3 py-6 text-center text-sm text-base-content/60">Nothing running or waiting.
          ${st.capacity.paused ? " Paused: new jobs wait until resumed." : " A runner starts when a matching job is queued."}</p>`
      : html`<table class="table table-sm table-modern table-pin-rows">
          <thead><tr><th class="w-28">State</th><th>Job</th><th class="hidden sm:table-cell">Runner</th><th class="w-20 text-right">For</th><th class="w-10"></th></tr></thead>
          <tbody>
            ${runners.map((r) => html`<tr key=${r.name}>
              <td><${StateLabel} state=${r.state} /></td>
              <td>${r.job ? job(r.job) : html`<span class="text-sm text-base-content/60">${r.note}</span>`}
                ${r.job && r.note && html`<div class="text-xs text-base-content/50">${r.note}</div>`}</td>
              <td class="hidden font-mono text-xs sm:table-cell">${r.name}${r.adopted && html` <span class="badge badge-soft badge-info badge-xs" title="Started before the controller's last restart">adopted</span>`}</td>
              <td class="text-right"><${Elapsed} t=${r.since} /></td>
              <td><${Link} href=${"/runners/" + encodeURIComponent(r.name) + "/logs"} cls="btn btn-ghost btn-xs btn-square" title="Runner output"><${Icon} name="scroll-text" /></${Link}></td>
            </tr>`)}
            ${waiting.map((j) => html`<tr key=${"q" + j.id}>
              <td><${StateLabel} state="waiting" long=${j.stuck} /></td>
              <td>${job(j)}</td>
              <td class="hidden text-xs text-base-content/50 sm:table-cell">no runner yet</td>
              <td class="text-right"><${Elapsed} t=${j.created} /></td><td></td>
            </tr>`)}
          </tbody></table>`}
  </${Panel}>`;
}

function DayLine({ day }) {
  const est = day.pickupEstimated > 0;
  const items = [
    [`${day.total}`, "jobs"],
    [`${day.ok}`, "succeeded"],
    [`${day.failed}`, "failed", day.failed > 0 ? "text-error" : ""],
    [`${day.canceled}`, "canceled"],
    [day.successPct < 0 ? "–" : `${day.successPct}%`, "success", "", "Succeeded out of succeeded + failed (cancels don't count)"],
    [day.pickupN ? (est ? "≥ " : "") + human(day.pickupMedian) : "–", "median pickup", "",
      est ? `${day.pickupEstimated} of ${day.pickupN} queue times are estimates later than the real ones, so the real median is at least this` : "Queued → runner assigned"],
    [day.total ? human(day.runMedian) : "–", "median run"],
    [`${day.jobMinutes}`, "job minutes", "", "Sum of job run times (runner start-up and clean-up not included)"],
  ];
  return html`<div class="flex shrink-0 flex-wrap gap-x-4 gap-y-1 border-b border-base-300 bg-base-200/40 px-3 py-1.5 text-xs">
    <span class="font-medium text-base-content/60">Last 24 h</span>
    ${items.map(([v, label, cls, title]) => html`<span title=${title}><b class=${"tabular-nums " + (cls || "")}>${v}</b> <span class="text-base-content/60">${label}</span></span>`)}
  </div>`;
}

function History({ d, loadAll }) {
  const [q, setQ] = useState("");
  const [res, setRes] = useState("");
  const [limit, setLimit] = useState(100);
  const st = d.st;
  const rows = useMemo(() => {
    const s = q.trim().toLowerCase();
    return d.jobs.filter((j) => (!res || resultClass(j.Result) === res) &&
      (!s || `${j.Repo} ${j.Workflow} ${j.Name} ${j.Runner}`.toLowerCase().includes(s)));
  }, [d.jobs, q, res]);
  const more = !d.allJobs && st.jobsTotal > d.jobs.length;
  return html`<${Panel} title="History" icon="history" cls="lg:min-h-48 lg:flex-1" top=${html`<${DayLine} day=${st.day} />`} right=${html`
      <label class="input input-xs w-44"><${Icon} name="search" cls="size-3.5 opacity-50" />
        <input type="search" placeholder="repo, workflow, job…" value=${q} onInput=${(e) => setQ(e.target.value)} aria-label="Filter jobs" /></label>
      <select class="select select-xs w-28" value=${res} onChange=${(e) => setRes(e.target.value)} aria-label="Result">
        <option value="">All results</option><option value="succeeded">Succeeded</option><option value="failed">Failed</option>
        <option value="canceled">Canceled</option><option value="unknown">Unknown</option></select>
      <span class="tabular-nums">${rows.length} of ${more ? `${d.jobs.length} loaded (${st.jobsTotal} kept)` : d.jobs.length}</span>
      ${more && html`<button class="btn btn-default btn-xs" onClick=${loadAll}>Load all</button>`}`}>
    ${rows.length === 0
      ? html`<p class="px-3 py-6 text-center text-sm text-base-content/60">${d.jobs.length ? "No jobs match." : "No jobs yet."}</p>`
      : html`<table class="table table-sm table-modern table-pin-rows">
        <thead><tr><th class="w-8 sm:w-28">Result</th><th>Job</th><th class="hidden md:table-cell">Repository</th><th class="hidden xl:table-cell">Runner</th>
          <th class="hidden text-right sm:table-cell" title="Queued → runner assigned">Pickup</th><th class="text-right">Ran</th><th class="text-right">Finished</th></tr></thead>
        <tbody>${rows.slice(0, limit).map((j) => html`<tr key=${j.Seq}>
          <td><${ResultBadge} result=${j.Result} /></td>
          <td class="max-w-0 w-full"><div class="truncate"><${Ext} href=${j.URL}><span class="font-medium">${j.Name}</span></${Ext}>
            <span class="text-xs text-base-content/60"> · ${j.Workflow}<span class="md:hidden"> · ${j.Repo}</span></span></div></td>
          <td class="hidden whitespace-nowrap text-base-content/70 md:table-cell">${j.Repo}</td>
          <td class="hidden whitespace-nowrap font-mono text-xs text-base-content/60 xl:table-cell">${j.Runner}</td>
          <td class="hidden whitespace-nowrap text-right tabular-nums sm:table-cell" title=${j.QueuedExact ? "" : "Estimate: GitHub sent no queue time, so this starts later than the real queue time"}>
            ${T(j.Queued) && !j.QueuedExact ? "≥ " : ""}${span(j.Queued, j.Assigned)}</td>
          <td class="whitespace-nowrap text-right tabular-nums">${span(j.Assigned, j.Finished)}</td>
          <td class="whitespace-nowrap text-right text-base-content/60" title=${T(j.Finished) ? fullTime(T(j.Finished)) : ""}>${T(j.Finished) ? clock(T(j.Finished)) : "–"}</td>
        </tr>`)}</tbody></table>
        ${rows.length > limit && html`<div class="border-t border-base-300 p-2 text-center">
          <button class="btn btn-ghost btn-xs" onClick=${() => setLimit(limit + 200)}>Show ${Math.min(200, rows.length - limit)} more</button></div>`}`}
  </${Panel}>`;
}

const KV = ({ rows }) => html`<dl class="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1.5 px-3 py-2 text-sm">
  ${rows.filter(Boolean).map(([k, v]) => html`<dt class="text-base-content/60">${k}</dt><dd class="min-w-0">${v}</dd>`)}</dl>`;

const PHASE = {
  starting: "starting", "self-test": "self-testing the image", "self-test-failed": "self-test failed, retrying",
  draining: "waiting for running jobs", connecting: "connecting to GitHub",
  running: "running", reconnecting: "reconnecting to GitHub", stopped: "stopped",
};

function SystemCard({ st }) {
  const ctl = st.controller, g = st.github, q = st.queue, disk = st.disk;
  const connected = ctl.phase === "running";
  return html`<${Panel} title="System" icon="server" cls="shrink-0">
    <${KV} rows=${[
      ["Controller", html`<span class="font-mono text-xs">${ctl.version}</span> · ${PHASE[ctl.phase] || ctl.phase}
        <span class="text-base-content/60"> · up <${Ago} t=${ctl.since} suffix="" /></span>
        ${ctl.problem && html`<div class="text-xs text-error">${ctl.problem}</div>`}`],
      ["GitHub", html`${connected ? html`<span class="text-success">connected</span>` : html`<span class="text-warning">not connected</span>`}
        ${T(g.at) && html`<div class="text-xs text-base-content/60" title="GitHub's own count for the scale set, sent with each message">
          GitHub says: ${g.assigned} assigned · ${g.running} running · ${g.registered} registered runner(s), <${Ago} t=${g.at} /></div>`}`],
      ["Scale set", html`<span class="font-mono text-xs">${ctl.scaleSet}${ctl.scaleSetId ? ` #${ctl.scaleSetId}` : ""}</span>
        <div class="mt-1 flex flex-wrap gap-1">${(ctl.labels || []).map((l) => html`<span class="badge badge-muted badge-xs font-mono">${l}</span>`)}</div>`],
      ["Queue check", q.enabled ? html`<${Ago} t=${q.checkedAt} />${q.error && html`<div class="text-xs text-warning">failing: ${q.error}</div>`}`
        : html`<span class="text-base-content/60">not yet run</span>`],
      ["Disk", html`<span class=${disk.low ? "text-error" : ""}>${gib(disk.free)} free</span>
        <span class="text-base-content/60"> · runners need ${gib(disk.min)} · measured <${Ago} t=${disk.at} /></span>`],
    ]} />
  </${Panel}>`;
}

function SelfTestLine({ t, image }) {
  if (!t) return html`<span class="text-base-content/60">not run (GHA_RUNNERS_SELFTEST=false)</span>`;
  if (t.image !== image) return html`<span class="text-base-content/60">not run for this image</span>`;
  const ok = !t.error && t.failures === 0;
  return html`<span class=${ok ? "text-success" : "text-error"}>${ok ? "passed" : t.error ? "could not run" : `${t.failures} failure(s)`}</span>
    <span class="text-base-content/60"> · <${Ago} t=${t.at} /> · took ${human(t.duration)}</span>`;
}

function UpdateLine({ im }) {
  if (!im.autoUpdate) return html`<span class="text-base-content/60">off</span>`;
  if (im.stage) return html`<span class="inline-flex items-center gap-1.5 text-info"><span class="loading loading-spinner loading-xs"></span>${im.stage}</span>
    <span class="text-base-content/60"> · <${Elapsed} t=${im.stageSince} /></span>`;
  if (im.pending) return html`<span class="text-info">rebuild queued</span>`;
  return html`${im.result || "first check pending"}${T(im.checkedAt) && html`<span class="text-base-content/60"> · checked <${Ago} t=${im.checkedAt} /></span>`}`;
}

function RebuildButton({ im, act, busy, cls = "btn-xs" }) {
  const ref = useRef(null);
  const why = !im.autoUpdate ? "Auto-update is off (GHA_RUNNERS_AUTO_UPDATE)" : im.stage ? "A rebuild is running" : im.pending ? "A rebuild is queued" : "";
  return html`<span title=${why}><button class=${"btn btn-default gap-1.5 " + cls} disabled=${!!why || busy.rebuild}
      onClick=${() => ref.current.showModal()}><${Icon} name="hammer" cls="size-3.5" />Rebuild</button></span>
    <dialog ref=${ref} class="modal"><div class="modal-box">
      <h3 class="flex items-center gap-2 text-lg font-semibold"><${Icon} name="hammer" cls="size-5" />Rebuild the runner image?</h3>
      <p class="py-3 text-sm text-base-content/70">The controller builds a fresh image and self-tests it. Runners switch to it only if the
        self-test passes; running jobs are not interrupted. Progress shows here as it happens.</p>
      <div class="modal-action"><form method="dialog"><button class="btn btn-ghost">Cancel</button></form>
        <button class="btn btn-primary" onClick=${() => { ref.current.close(); act("rebuild"); }}>Rebuild runner image</button></div>
    </div><form method="dialog" class="modal-backdrop"><button>close</button></form></dialog>`;
}

function ImageCard({ st, act, busy, cls }) {
  const im = st.image;
  const latest = !im.latest ? "" : im.latest === im.runnerVersion ? "latest" : `${im.latest} available`;
  return html`<${Panel} title="Runner image" icon="box" cls=${cls} right=${html`<${RebuildButton} im=${im} act=${act} busy=${busy} />
      <${Link} href="/image" cls="btn btn-ghost btn-xs">Details</${Link}>`}>
    <${KV} rows=${[
      ["Image", html`<span class="block truncate font-mono text-xs" title=${im.ref}>${im.ref}</span>`],
      ["Runner", html`<span class="font-mono">${im.runnerVersion || "unknown"}</span>${latest && html`<span class="text-base-content/60"> · ${latest}</span>`}`],
      ["Self-test", html`<${SelfTestLine} t=${im.selfTest} image=${im.ref} />`],
      ["Auto-update", html`<${UpdateLine} im=${im} />`],
      im.failure && ["Last failure", html`<span class="text-error">${im.failure}</span><span class="text-base-content/60"> · <${Ago} t=${im.failureAt} /></span>`],
    ]} />
  </${Panel}>`;
}

function eventIcon(e) {
  if (e.result) {
    const c = resultClass(e.result);
    return { succeeded: ["circle-check", "text-success"], failed: ["circle-x", "text-error"], canceled: ["circle-slash", "text-base-content/50"],
      unknown: ["circle-help", "text-base-content/50"] }[c];
  }
  return { info: ["circle-dot", "text-base-content/40"], warn: ["triangle-alert", "text-warning"], error: ["circle-x", "text-error"] }[e.level] ||
    ["circle-dot", "text-base-content/40"];
}

function Activity({ events }) {
  const [problems, setProblems] = useState(false);
  const shown = problems ? events.filter((e) => e.level !== "info") : events;
  return html`<${Panel} title="Activity" icon="list" cls="lg:min-h-40 lg:flex-1" right=${html`
      <label class="flex cursor-pointer items-center gap-1.5"><input type="checkbox" class="checkbox checkbox-xs" checked=${problems}
        onChange=${(e) => setProblems(e.target.checked)} />problems only</label>`}>
    ${shown.length === 0 ? html`<p class="px-3 py-6 text-center text-sm text-base-content/60">${problems ? "No problems logged." : "Nothing yet."}</p>`
      : html`<ol class="divide-y divide-base-300">
        ${shown.slice(0, 300).map((e) => {
          const [icon, cls] = eventIcon(e);
          const ms = T(e.time);
          return html`<li key=${e.seq} class="flex gap-2 px-3 py-1.5 text-xs">
            <${Icon} name=${icon} cls=${"mt-px size-3.5 " + cls} />
            <time class="shrink-0 tabular-nums text-base-content/50" datetime=${e.time} title=${fullTime(ms)}>${clock(ms, true)}</time>
            <span class="min-w-0 break-words">${e.url ? html`<${Ext} href=${e.url}>${e.text}</${Ext}>` : e.text}</span></li>`;
        })}</ol>`}
  </${Panel}>`;
}

// ---- runner image page

function TestOutput({ title, t }) {
  if (!t) return null;
  return html`<${Panel} title=${title} icon="shield-check" cls="lg:min-h-32" right=${html`<span class="font-mono">${t.image}</span>`}
    top=${html`<div class="shrink-0 px-3 py-2 text-sm"><${SelfTestLine} t=${t} image=${t.image} /></div>`}>
    ${t.error && html`<div class="border-t border-base-300 px-3 py-2 text-sm text-error">${t.error}</div>`}
    ${t.output && html`<pre class="max-h-96 overflow-auto lg:max-h-none lg:overflow-visible border-t border-base-300 bg-base-200/50 p-3 font-mono text-xs whitespace-pre-wrap">${t.output}</pre>`}
  </${Panel}>`;
}

function ImagePage({ st, act, busy }) {
  const im = st.image;
  const [sw, setSw] = useState(null);
  const [q, setQ] = useState("");
  useEffect(() => {
    let live = true;
    setSw(null);
    fetch("/api/software", { cache: "no-store" }).then((r) => (r.status === 401 ? location.assign("/login") : r.json()))
      .then((j) => { if (live && j) setSw(j); }).catch(() => { if (live) setSw({ error: "Could not load the software list.", rows: [] }); });
    return () => { live = false; };
  }, [im.ref]);
  const rows = (sw && sw.rows || []).filter((r) => !q || r.join(" ").toLowerCase().includes(q.trim().toLowerCase()));
  return html`<div class="grid grid-cols-1 gap-3 lg:min-h-0 lg:flex-1 lg:grid-cols-2 lg:grid-rows-[minmax(0,1fr)]">
    <div class="flex min-w-0 flex-col gap-3 lg:min-h-0 lg:overflow-y-auto">
      <${ImageCard} st=${st} act=${act} busy=${busy} cls="shrink-0" />
      <${TestOutput} title="Self-test of the active image" t=${im.selfTest && im.selfTest.image === im.ref ? im.selfTest : null} />
      <${TestOutput} title="Failed self-test of the last rebuild" t=${im.failedTest} />
    </div>
    <${Panel} title="Installed software" icon="package" right=${html`
        <label class="input input-xs w-40"><${Icon} name="search" cls="size-3.5 opacity-50" />
          <input type="search" placeholder="Filter tools…" value=${q} onInput=${(e) => setQ(e.target.value)} aria-label="Filter tools" /></label>
        <span class="tabular-nums">${sw && !sw.error ? rows.length : "–"} tools</span>`}>
      ${!sw ? html`<p class="px-3 py-6 text-center text-sm text-base-content/60"><span class="loading loading-spinner loading-xs"></span> Reading the image…</p>`
        : sw.error ? html`<p class="px-3 py-4 text-sm text-error">${sw.error}</p>`
        : html`<table class="table table-sm table-modern table-pin-rows"><thead><tr><th>Tool</th><th>Version</th></tr></thead>
          <tbody>${rows.map((r) => html`<tr>${r.map((c, i) => html`<td class=${i ? "font-mono text-xs text-base-content/80" : "font-medium"}>${c}</td>`)}</tr>`)}</tbody></table>`}
    </${Panel}>
  </div>`;
}

// ---- runner output page

function LogsPage({ name, st }) {
  const [lines, setLines] = useState([]);
  const [status, setStatus] = useState({ s: "connecting" });
  const box = useRef(null);
  const pinned = useRef(true);
  useEffect(() => {
    setLines([]);
    setStatus({ s: "connecting" });
    const es = new EventSource("/events/runners/" + encodeURIComponent(name) + "/logs");
    // Also after a reconnect, when the server sends the last lines again: start over, don't repeat them.
    es.onopen = () => { setLines([]); setStatus({ s: "live" }); };
    es.addEventListener("lines", (e) => {
      const more = JSON.parse(e.data);
      setLines((l) => l.concat(more).slice(-5000));
    });
    es.addEventListener("end", (e) => { setStatus({ s: "ended", msg: JSON.parse(e.data).message }); es.close(); });
    es.onerror = () => { if (es.readyState === EventSource.CLOSED) setStatus({ s: "ended", msg: "The stream was refused (signed out?). Reload to retry." }); };
    return () => es.close();
  }, [name]);
  useEffect(() => { if (pinned.current && box.current) box.current.scrollTop = box.current.scrollHeight; }, [lines]);
  const r = st.runners.find((x) => x.name === name);
  return html`<div class="flex flex-col gap-3 lg:min-h-0 lg:flex-1">
    <div class="flex shrink-0 flex-wrap items-center gap-x-4 gap-y-1">
      <${Link} href="/" cls="btn btn-ghost btn-sm gap-1.5"><${Icon} name="arrow-left" />Overview</${Link}>
      <h1 class="font-mono text-base font-semibold">${name}</h1>
      ${r ? html`<span class="text-sm"><${StateLabel} state=${r.state} /></span>` : html`<span class="badge badge-muted badge-sm">no longer running</span>`}
      ${r && r.job && html`<span class="min-w-0 truncate text-sm text-base-content/70"><${Ext} href=${r.job.URL}>${r.job.Repo} · ${r.job.Name}</${Ext}></span>`}
      <span class="ml-auto inline-flex items-center gap-2 text-xs text-base-content/60">
        ${status.s === "live" ? html`<span class="live-dot pulse bg-success"></span>streaming`
          : status.s === "connecting" ? html`<span class="loading loading-spinner loading-xs"></span>connecting`
          : html`<span class="live-dot bg-base-content/30"></span>ended`}</span>
    </div>
    <div class="overflow-hidden rounded-box border border-base-300 bg-neutral lg:min-h-0 lg:flex-1">
      <pre ref=${box} onScroll=${(e) => { const b = e.target; pinned.current = b.scrollHeight - b.scrollTop - b.clientHeight < 40; }}
        class="h-[calc(100vh-12rem)] overflow-auto p-3 lg:h-full font-mono text-xs leading-relaxed whitespace-pre-wrap text-neutral-content/90">${lines.join("\n")}
${status.s === "ended" && html`<span class="text-warning">— ${status.msg}</span>`}</pre>
    </div>
    <p class="shrink-0 text-xs text-base-content/50">The runner container's own output (last 500 lines, then live). Step logs are on GitHub.</p>
  </div>`;
}

render(html`<${App} />`, document.getElementById("app"));
