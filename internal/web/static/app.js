// gha-runners web UI behaviour. Loaded in <head> (not deferred) so the theme applies before paint.
// The pages work without it: forms post normally and the server renders everything.
(() => {
  "use strict";

  // ---- theme: "system" (no data-theme; daisyUI follows prefers-color-scheme), "light" or "dark"
  const root = document.documentElement;
  const store = {
    get: (k) => { try { return localStorage.getItem(k); } catch { return null; } },
    set: (k, v) => { try { v ? localStorage.setItem(k, v) : localStorage.removeItem(k); } catch { /* private mode */ } },
  };
  const applyTheme = (t) => {
    if (t === "light" || t === "dark") root.dataset.theme = t; else delete root.dataset.theme;
    document.querySelectorAll("[data-theme-icon]").forEach((el) => { el.hidden = el.dataset.themeIcon !== (t || "system"); });
  };
  applyTheme(store.get("theme"));

  const ready = (fn) => document.readyState === "loading" ? document.addEventListener("DOMContentLoaded", fn) : fn();

  ready(() => {
    applyTheme(store.get("theme"));

    document.addEventListener("click", (e) => {
      const toggle = e.target.closest("[data-theme-toggle]");
      if (toggle) {
        const order = ["system", "light", "dark"];
        const next = order[(order.indexOf(store.get("theme") || "system") + 1) % order.length];
        store.set("theme", next === "system" ? null : next);
        applyTheme(next);
        toggle.title = "Theme: " + next;
      }
      const opener = e.target.closest("[data-open]");
      if (opener) document.getElementById(opener.dataset.open)?.showModal();
      const closer = e.target.closest("[data-dismiss]");
      if (closer) closer.closest(".alert")?.remove();
    });

    // Flash messages arrive as ?msg=...; show once, then drop it from the URL so a reload doesn't repeat it.
    const url = new URL(location.href);
    if (url.searchParams.has("msg")) {
      url.searchParams.delete("msg");
      history.replaceState(null, "", url.pathname + url.search + url.hash);
    }
    document.querySelectorAll("[data-autohide]").forEach((el) => {
      setTimeout(() => { el.classList.add("opacity-0"); setTimeout(() => el.remove(), 300); }, 6000);
    });

    // Client-side table filter: <input data-filter="tbl-id">, optional <select data-filter-result="tbl-id">.
    // Rows carry data-search (lower-case text) and data-result.
    const filter = (id) => {
      const table = document.getElementById(id);
      if (!table) return;
      const q = (document.querySelector(`[data-filter="${id}"]`)?.value || "").trim().toLowerCase();
      const res = document.querySelector(`[data-filter-result="${id}"]`)?.value || "";
      let shown = 0;
      table.querySelectorAll("tbody tr[data-search]").forEach((tr) => {
        const ok = (!q || tr.dataset.search.includes(q)) && (!res || tr.dataset.result === res);
        tr.hidden = !ok;
        if (ok) shown++;
      });
      const count = document.querySelector(`[data-filter-count="${id}"]`);
      if (count) count.textContent = String(shown);
      const empty = document.querySelector(`[data-filter-empty="${id}"]`);
      if (empty) empty.hidden = shown !== 0;
    };
    document.addEventListener("input", (e) => {
      const id = e.target.dataset?.filter || e.target.dataset?.filterResult;
      if (id) filter(id);
    });

    // Logs: stay pinned to the bottom unless the reader scrolled up.
    const pinLogs = () => {
      const box = document.getElementById("log-box");
      if (box && box.dataset.pinned !== "false") box.scrollTop = box.scrollHeight;
    };
    document.addEventListener("scroll", (e) => {
      const box = e.target;
      if (box.id === "log-box") box.dataset.pinned = String(box.scrollHeight - box.scrollTop - box.clientHeight < 40);
    }, true);
    pinLogs();

    // htmx live regions: skip polling while the tab is hidden. Only the text inside #log-box is
    // swapped, so the box keeps its scroll state.
    document.addEventListener("htmx:beforeRequest", (e) => { if (document.hidden) e.preventDefault(); });
    document.addEventListener("htmx:afterSwap", () => {
      pinLogs();
      document.querySelectorAll("[data-filter]").forEach((el) => filter(el.dataset.filter));
    });
    // Connection trouble while polling: show the offline badge until the next successful refresh.
    const offline = (on) => document.querySelectorAll("[data-offline]").forEach((el) => { el.hidden = !on; });
    document.addEventListener("htmx:sendError", () => offline(true));
    document.addEventListener("htmx:responseError", () => offline(true));
    document.addEventListener("htmx:afterRequest", (e) => { if (e.detail.successful) offline(false); });
  });
})();
