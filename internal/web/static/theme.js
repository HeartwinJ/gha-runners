// Applies the saved theme before the page paints (loaded in <head>, not deferred) and wires the
// login page's theme button. The app (app.js) uses window.ghaTheme for its own button.
// Themes: "system" (no data-theme; daisyUI follows prefers-color-scheme), "light" or "dark".
(() => {
  "use strict";
  const root = document.documentElement;
  const order = ["system", "light", "dark"];
  const get = () => {
    try { return localStorage.getItem("theme") || "system"; } catch { return "system"; }
  };
  const apply = (t) => {
    if (t === "light" || t === "dark") root.dataset.theme = t; else delete root.dataset.theme;
    document.querySelectorAll("[data-theme-icon]").forEach((el) => { el.hidden = el.dataset.themeIcon !== t; });
  };
  const next = () => {
    const t = order[(order.indexOf(get()) + 1) % order.length];
    try { t === "system" ? localStorage.removeItem("theme") : localStorage.setItem("theme", t); } catch { /* private mode */ }
    apply(t);
    return t;
  };
  window.ghaTheme = { get, next };
  apply(get());
  document.addEventListener("DOMContentLoaded", () => apply(get()));
  document.addEventListener("click", (e) => { if (e.target.closest("[data-theme-toggle]")) next(); });
})();
