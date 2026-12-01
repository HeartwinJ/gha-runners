// Package web serves the web UI (login, dashboard with controls, job history, runner logs, image
// software list), a small JSON API, and an unauthenticated health check.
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
	maxFailures   = 5
	failureWindow = time.Minute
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
//	/, /history, /software, /runners/{name}/logs   pages (session)
//	/control/...    POST forms: pause, resume, max runners, rebuild (session + same-origin check)
//	/api/status     JSON (session, or HTTP basic auth with the password)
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
	mux.HandleFunc("GET /{$}", s.page(s.dashboard))
	mux.HandleFunc("GET /history", s.page(s.history))
	mux.HandleFunc("GET /software", s.page(s.softwarePage))
	mux.HandleFunc("GET /runners/{name}/logs", s.page(s.runnerLogs))
	mux.HandleFunc("POST /control/{action}", s.page(s.control))
	mux.HandleFunc("GET /api/status", s.api(s.apiStatus))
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
	ck, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	expStr, _, ok := strings.Cut(ck.Value, ".")
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if !ok || err != nil || time.Now().Unix() > exp {
		return false
	}
	return hmac.Equal([]byte(ck.Value), []byte(s.sign(exp)))
}

func secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// clientIP identifies a client for login rate limiting (Cloudflare's header when behind the tunnel).
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// tooManyFailures reports whether the client must wait; record adds a failure first.
func (s *server) tooManyFailures(ip string, record bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var recent []time.Time
	for _, t := range s.failures[ip] {
		if now.Sub(t) < failureWindow {
			recent = append(recent, t)
		}
	}
	if record {
		recent = append(recent, now)
	}
	if len(recent) == 0 {
		delete(s.failures, ip)
	} else {
		s.failures[ip] = recent
	}
	return len(recent) >= maxFailures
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
			if r.Header.Get("HX-Request") != "" {
				// A live-refresh request after the session expired: send the whole page to the login.
				w.Header().Set("HX-Redirect", "/login")
				w.WriteHeader(http.StatusNoContent)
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
		ip := clientIP(r)
		_, pw, ok := r.BasicAuth()
		if !ok || s.tooManyFailures(ip, false) || !s.passwordOK(pw) {
			if ok {
				s.tooManyFailures(ip, true)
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

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.sessionOK(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, "login", map[string]any{"Error": r.URL.Query().Get("error")})
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if s.tooManyFailures(ip, false) {
		http.Redirect(w, r, "/login?error=Too+many+attempts%3B+wait+a+minute.", http.StatusSeeOther)
		return
	}
	if !s.passwordOK(r.PostFormValue("password")) {
		s.tooManyFailures(ip, true)
		s.log.Warn("failed login", "client", ip)
		time.Sleep(500 * time.Millisecond)
		http.Redirect(w, r, "/login?error=Wrong+password.", http.StatusSeeOther)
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
	if st.Phase == "stopped" {
		http.Error(w, st.Phase+": "+st.Problem, http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte(st.Phase + "\n"))
}

func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	s.render(w, "dashboard", dashboardData(s.c.Snapshot(), r.URL.Query().Get("msg"), time.Now()))
}

func dashboardData(st controller.Status, msg string, now time.Time) map[string]any {
	busy := 0
	for _, rn := range st.Runners {
		if rn.Job != nil && rn.Finishing.IsZero() {
			busy++
		}
	}
	recent := st.Jobs
	if len(recent) > 15 {
		recent = recent[:15]
	}
	return map[string]any{"S": st, "Msg": msg, "Limit": controller.MaxRunnersLimit, "Busy": busy, "Recent": recent,
		"Day": summarize(st.Jobs, now.Add(-24*time.Hour)), "Uptime": now.Sub(st.Since)}
}

// daySummary describes the jobs finished since a point in time.
type daySummary struct {
	Total, OK, Failed, SuccessPct, QueueN, RunnerMinutes int
	MedianQueue, MedianRun                               time.Duration
}

func summarize(jobs []controller.Job, since time.Time) daySummary {
	var d daySummary
	var queue, run []time.Duration
	var total time.Duration
	for _, j := range jobs {
		if j.Finished.Before(since) {
			continue
		}
		d.Total++
		switch j.Result {
		case "succeeded":
			d.OK++
		case "canceled", "skipped":
		default:
			d.Failed++
		}
		if !j.Queued.IsZero() && !j.Assigned.IsZero() {
			queue = append(queue, max(j.Assigned.Sub(j.Queued), 0))
		}
		if !j.Assigned.IsZero() {
			r := max(j.Finished.Sub(j.Assigned), 0)
			run = append(run, r)
			total += r
		}
	}
	if d.Total > 0 {
		d.SuccessPct = d.OK * 100 / d.Total
	}
	d.QueueN = len(queue)
	d.MedianQueue, d.MedianRun = median(queue), median(run)
	d.RunnerMinutes = int(total.Minutes() + 0.5)
	return d
}

func median(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	slices.Sort(ds)
	if len(ds)%2 == 1 {
		return ds[len(ds)/2]
	}
	return (ds[len(ds)/2-1] + ds[len(ds)/2]) / 2
}

func (s *server) history(w http.ResponseWriter, r *http.Request) {
	st := s.c.Snapshot()
	var ok, failed, canceled int
	for _, j := range st.Jobs {
		switch j.Result {
		case "succeeded":
			ok++
		case "canceled", "skipped":
			canceled++
		default:
			failed++
		}
	}
	s.render(w, "history", map[string]any{"Jobs": st.Jobs, "OK": ok, "Failed": failed, "Canceled": canceled})
}

func (s *server) softwarePage(w http.ResponseWriter, r *http.Request) {
	image, list, err := s.c.Software(r.Context())
	data := map[string]any{"Image": image, "Rows": markdownTable(list)}
	if err != nil {
		data["Error"] = err.Error()
	}
	s.render(w, "software", data)
}

func (s *server) runnerLogs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	out, err := s.c.RunnerLogs(r.Context(), name)
	data := map[string]any{"Name": name, "Logs": out}
	if err != nil {
		data["Error"] = err.Error()
	}
	s.render(w, "logs", data)
}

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
		if perr != nil || n < 1 {
			err = errBadMax
		} else {
			err, msg = s.c.SetMaxRunners(n), "Max runners set to "+strconv.Itoa(n)+"."
		}
	case "rebuild":
		if s.c.RequestRebuild() {
			msg = "Rebuild requested: the new image is self-tested before runners use it."
		} else {
			msg = "Rebuild not started: auto-update is off or a rebuild is already pending."
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		msg = "Failed: " + err.Error()
	}
	s.log.Info("control", "action", r.PathValue("action"), "client", clientIP(r), "result", msg)
	http.Redirect(w, r, "/?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

type webError string

func (e webError) Error() string { return string(e) }

const errBadMax = webError("max runners must be a whole number of at least 1")

func (s *server) apiStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.c.Snapshot())
}

func (s *server) apiRebuild(w http.ResponseWriter, r *http.Request) {
	if !s.c.RequestRebuild() {
		http.Error(w, "auto-update is off or a rebuild is already pending", http.StatusConflict)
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
