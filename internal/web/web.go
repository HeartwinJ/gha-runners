// Package web serves the web UI, a small JSON API, and an unauthenticated health check. The UI is
// one page (internal/web/static/app.js) fed by a Server-Sent Events stream of the controller state.
package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/controller"
)

const (
	cookieName = "gha_runners_session"
	sessionTTL = 12 * time.Hour
	// Failed logins allowed per client per window before it is told to wait.
	maxFailures = 5
	// The same per network peer, whatever client address its headers claim: CF-Connecting-IP can be
	// made up by anyone who reaches the controller directly. Behind the tunnel all clients share it.
	maxPeerFailures = 30
	failureWindow   = time.Minute
)

type server struct {
	c        *controller.Controller
	log      *slog.Logger
	password [32]byte // sha256 of the password; compared in constant time
	key      []byte   // signs session cookies; random per start (a restart logs everyone out)

	mu       sync.Mutex
	failures map[string][]time.Time
}

// Handler returns the HTTP handler.
//
//	/healthz        200 while the controller works (no auth; for the container health check)
//	/static/...     CSS, JS, font, icon (no auth)
//	/login          sign in with the instance password (session cookie)
//	/, /image, /runners/{name}/logs   the app (session)
//	/events         live state stream (SSE; session)
//	/events/runners/{name}/logs       live runner output (SSE; session)
//	/control/...    POST: pause, resume, max runners, rebuild; JSON reply (session + same-origin check)
//	/api/software   JSON software list of the runner image (session)
//	/api/status, /api/jobs   JSON (session, or HTTP basic auth with the password)
//	/api/rebuild    POST (basic auth + X-GHA-Runners header, or session)
func Handler(c *controller.Controller, password string, log *slog.Logger) http.Handler {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	s := &server{c: c, log: log, password: sha256.Sum256([]byte(password)), key: key, failures: map[string][]time.Time{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.Handle("GET /static/", serveStatic())
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, assetURL("favicon.svg"), http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.page(s.logout))
	mux.HandleFunc("GET /{$}", s.page(s.app))
	mux.HandleFunc("GET /image", s.page(s.app))
	mux.HandleFunc("GET /runners/{name}/logs", s.page(s.app))
	mux.HandleFunc("GET /history", s.page(redirect("/")))
	mux.HandleFunc("GET /software", s.page(redirect("/image")))
	mux.HandleFunc("GET /events", s.live(s.events))
	mux.HandleFunc("GET /events/runners/{name}/logs", s.live(s.runnerLogs))
	mux.HandleFunc("GET /api/session", s.live(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	mux.HandleFunc("GET /api/software", s.live(s.apiSoftware))
	mux.HandleFunc("POST /control/{action}", s.page(s.control))
	mux.HandleFunc("GET /api/status", s.api(s.apiStatus))
	mux.HandleFunc("GET /api/jobs", s.api(s.apiJobs))
	mux.HandleFunc("POST /api/rebuild", s.api(s.apiRebuild))
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' data:; "+
			"connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// ---- authentication

func (s *server) passwordOK(pw string) bool {
	got := sha256.Sum256([]byte(pw))
	return subtle.ConstantTimeCompare(got[:], s.password[:]) == 1
}

func (s *server) sign(exp int64) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(strconv.FormatInt(exp, 10)))
	return strconv.FormatInt(exp, 10) + "." + hex.EncodeToString(m.Sum(nil))
}

func (s *server) sessionOK(r *http.Request) bool {
	return !s.sessionExpiry(r).IsZero()
}

// sessionExpiry is when the request's session ends (zero if it has none or it is invalid).
func (s *server) sessionExpiry(r *http.Request) time.Time {
	ck, err := r.Cookie(cookieName)
	if err != nil {
		return time.Time{}
	}
	expStr, _, ok := strings.Cut(ck.Value, ".")
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if !ok || err != nil || time.Now().Unix() > exp || !hmac.Equal([]byte(ck.Value), []byte(s.sign(exp))) {
		return time.Time{}
	}
	return time.Unix(exp, 0)
}

func secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// clientIP identifies a client for login rate limiting and the log (Cloudflare's header when behind
// the tunnel; not trustworthy otherwise, see maxPeerFailures).
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}
	return peerIP(r)
}

// peerIP is the address the connection comes from.
func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// tooManyFailures reports whether the client must wait before trying a password again.
func (s *server) tooManyFailures(r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropOldFailures()
	return len(s.failures["client "+clientIP(r)]) >= maxFailures || len(s.failures["peer "+peerIP(r)]) >= maxPeerFailures
}

// recordFailure counts a wrong password.
func (s *server) recordFailure(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropOldFailures()
	for _, k := range []string{"client " + clientIP(r), "peer " + peerIP(r)} {
		s.failures[k] = append(s.failures[k], time.Now())
	}
}

// dropOldFailures forgets failures outside the window, for all clients. Caller holds s.mu.
func (s *server) dropOldFailures() {
	for k, ts := range s.failures {
		ts = slices.DeleteFunc(ts, func(t time.Time) bool { return time.Since(t) >= failureWindow })
		if len(ts) == 0 {
			delete(s.failures, k)
		} else {
			s.failures[k] = ts
		}
	}
}

// sameOrigin rejects cross-site form posts (in addition to the SameSite=Strict cookie).
func sameOrigin(r *http.Request) bool {
	src := r.Header.Get("Origin")
	if src == "" {
		src = r.Header.Get("Referer")
	}
	if src == "" {
		return false
	}
	u, err := url.Parse(src)
	return err == nil && u.Host == r.Host
}

// page wraps browser pages: session required (else redirect to /login); POSTs must be same-origin.
func (s *server) page(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.sessionOK(r) {
			if r.Method == http.MethodPost {
				http.Error(w, "signed out", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// live wraps the app's streams and data requests: a session is required, else 401 (the app then
// goes to the login page; a redirect would be followed silently by EventSource and fetch).
func (s *server) live(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.sessionOK(r) {
			http.Error(w, "signed out", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func redirect(to string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, to, http.StatusMovedPermanently) }
}

// api wraps the JSON API: a session, or HTTP basic auth (any user name, the instance password).
// Basic-auth POSTs must carry X-GHA-Runners, which browsers can't add cross-site without a CORS
// preflight that this server never approves.
func (s *server) api(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.sessionOK(r) {
			if r.Method == http.MethodPost && !sameOrigin(r) {
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
			next(w, r)
			return
		}
		_, pw, ok := r.BasicAuth()
		if !ok || s.tooManyFailures(r) || !s.passwordOK(pw) {
			if ok {
				s.recordFailure(r)
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="gha-runners", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("X-GHA-Runners") == "" {
			http.Error(w, "missing X-GHA-Runners header", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// loginErrors are the messages /login?error=<key> can show (never text from the URL itself).
var loginErrors = map[string]string{
	"password": "Wrong password.",
	"wait":     "Too many attempts; wait a minute.",
}

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.sessionOK(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, "login", map[string]any{"Error": loginErrors[r.URL.Query().Get("error")]})
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if s.tooManyFailures(r) {
		http.Redirect(w, r, "/login?error=wait", http.StatusSeeOther)
		return
	}
	if !s.passwordOK(r.PostFormValue("password")) {
		s.recordFailure(r)
		s.log.Warn("failed login", "client", clientIP(r), "peer", peerIP(r))
		time.Sleep(500 * time.Millisecond)
		http.Redirect(w, r, "/login?error=password", http.StatusSeeOther)
		return
	}
	exp := time.Now().Add(sessionTTL).Unix()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.sign(exp), Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- pages

func (s *server) healthz(w http.ResponseWriter, r *http.Request) {
	st := s.c.Snapshot()
	if st.Phase == "stopped" || st.Phase == "self-test-failed" { // why is only shown after signing in
		http.Error(w, st.Phase, http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte(st.Phase + "\n"))
}

// app serves the page shell; app.js renders everything from the live stream.
func (s *server) app(w http.ResponseWriter, r *http.Request) {
	s.render(w, "app", nil)
}

func (s *server) apiSoftware(w http.ResponseWriter, r *http.Request) {
	image, list, err := s.c.Software(r.Context())
	out := map[string]any{"image": image, "rows": markdownTable(list), "error": ""}
	if err != nil {
		out["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) apiJobs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.c.Snapshot().Jobs)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// control changes a setting and replies {"ok", "message"}; the new state arrives on the stream.
func (s *server) control(w http.ResponseWriter, r *http.Request) {
	var err error
	msg := ""
	switch r.PathValue("action") {
	case "pause":
		err, msg = s.c.SetPaused(true), "Paused: no new jobs are taken; running jobs finish."
	case "resume":
		err, msg = s.c.SetPaused(false), "Resumed: taking jobs."
	case "max":
		n, perr := strconv.Atoi(r.PostFormValue("max"))
		switch {
		case perr != nil || n < 0:
			err = errBadMax
		case n == 0:
			err, msg = s.c.SetMaxRunners(0), "Max runners reset to the default."
		default:
			err, msg = s.c.SetMaxRunners(n), "Max runners set to "+strconv.Itoa(n)+"."
		}
	case "rebuild":
		if s.c.RequestRebuild() {
			msg = "Rebuild requested: the new image is self-tested before runners use it."
		} else {
			err = errNoRebuild
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		msg = err.Error()
	}
	s.log.Info("control", "action", r.PathValue("action"), "client", clientIP(r), "result", msg)
	code := http.StatusOK
	if err != nil {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, map[string]any{"ok": err == nil, "message": msg})
}

type webError string

func (e webError) Error() string { return string(e) }

const (
	errBadMax    = webError("max runners must be a whole number (0 = the default)")
	errNoRebuild = webError("rebuild not started: auto-update is off or a rebuild is already pending")
)

func (s *server) apiStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.c.Snapshot())
}

func (s *server) apiRebuild(w http.ResponseWriter, r *http.Request) {
	if !s.c.RequestRebuild() {
		http.Error(w, errNoRebuild.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte("rebuild requested; see the status page\n"))
}

func (s *server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pages.ExecuteTemplate(w, name, data); err != nil {
		s.log.Error("render page", "page", name, "error", err)
	}
}

// markdownTable turns the rows of a Markdown table into cells (the image's SOFTWARE.md).
func markdownTable(md string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(md, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "|---") {
			continue
		}
		var cells []string
		for _, c := range strings.Split(strings.Trim(line, "|"), "|") {
			cells = append(cells, strings.TrimSpace(c))
		}
		rows = append(rows, cells)
	}
	if len(rows) > 0 && len(rows[0]) > 0 && rows[0][0] == "Tool" {
		rows = rows[1:] // header row
	}
	return rows
}
