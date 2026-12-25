package web

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/config"
	"github.com/HeartwinJ/gha-runners/internal/controller"
	"github.com/HeartwinJ/gha-runners/internal/github"
)

const testPassword = "correct horse battery"

func newTestServer(t *testing.T) (*httptest.Server, *controller.Controller) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
	cfg := &config.Config{GitHubURL: "https://github.com/acme", AppClientID: "Iv23test", AppInstallationID: 1,
		AppPrivateKey: pemKey, ScaleSetName: "gha-runners", MaxRunners: 2, StateDir: t.TempDir(), UIPassword: testPassword}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := controller.New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Handler(c, testPassword, log))
	t.Cleanup(srv.Close)
	return srv, c
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func post(t *testing.T, srv *httptest.Server, path string, form url.Values, cookie *http.Cookie, origin bool) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin {
		req.Header.Set("Origin", srv.URL)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func login(t *testing.T, srv *httptest.Server) *http.Cookie {
	t.Helper()
	resp := post(t, srv, "/login", url.Values{"password": {testPassword}}, nil, true)
	for _, ck := range resp.Cookies() {
		if ck.Name == cookieName {
			return ck
		}
	}
	t.Fatalf("login set no session cookie (status %d)", resp.StatusCode)
	return nil
}

func TestPagesNeedLogin(t *testing.T) {
	srv, _ := newTestServer(t)
	resp, err := noRedirect().Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("GET / without session: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp := post(t, srv, "/login", url.Values{"password": {"wrong"}}, nil, true); !strings.Contains(resp.Header.Get("Location"), "error") {
		t.Fatalf("wrong password not rejected: %s", resp.Header.Get("Location"))
	}
	if resp := post(t, srv, "/login", url.Values{"password": {testPassword}}, nil, false); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site login not refused: %d", resp.StatusCode)
	}
}

func TestLoginRateLimit(t *testing.T) {
	srv, _ := newTestServer(t)
	for range maxFailures {
		post(t, srv, "/login", url.Values{"password": {"wrong"}}, nil, true)
	}
	resp := post(t, srv, "/login", url.Values{"password": {testPassword}}, nil, true)
	if !strings.Contains(resp.Header.Get("Location"), "error=wait") {
		t.Fatalf("correct password accepted during lockout: %s", resp.Header.Get("Location"))
	}
}

// A made-up CF-Connecting-IP per attempt must not get around the limit.
func TestLoginRateLimitPerPeer(t *testing.T) {
	s := &server{failures: map[string][]time.Time{}}
	req := func(i int) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/login", nil)
		r.Header.Set("CF-Connecting-IP", fmt.Sprintf("192.0.2.%d", i))
		return r
	}
	for i := range maxPeerFailures {
		if s.tooManyFailures(req(i)) {
			t.Fatalf("locked out after %d failures from different clients", i)
		}
		s.recordFailure(req(i))
	}
	if !s.tooManyFailures(req(200)) {
		t.Fatal("spoofed client addresses are not limited")
	}
	for k := range s.failures { // the window passes
		s.failures[k] = []time.Time{time.Now().Add(-2 * failureWindow)}
	}
	if s.tooManyFailures(req(200)) || len(s.failures) != 0 {
		t.Fatalf("old failures kept: %d", len(s.failures))
	}
}

func TestLoginErrorText(t *testing.T) {
	srv, _ := newTestServer(t)
	if _, body := get(t, srv, "/login?error=password", nil); !strings.Contains(body, "Wrong password.") {
		t.Fatal("known error not shown")
	}
	if _, body := get(t, srv, "/login?error=Call+555", nil); strings.Contains(body, "555") {
		t.Fatal("login page shows text from the URL")
	}
}

func get(t *testing.T, srv *httptest.Server, path string, cookie *http.Cookie) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestAppAndControls(t *testing.T) {
	srv, c := newTestServer(t)
	ck := login(t, srv)
	for _, path := range []string{"/", "/image", "/runners/nope/logs"} {
		if resp, body := get(t, srv, path, ck); resp.StatusCode != http.StatusOK || !strings.Contains(body, `id="app"`) {
			t.Fatalf("GET %s: %d", path, resp.StatusCode)
		}
	}
	if resp, _ := get(t, srv, "/history", ck); resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/" {
		t.Fatalf("old /history: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	// The app's streams and data answer 401 without a session (EventSource would follow a redirect).
	for _, path := range []string{"/events", "/api/session", "/api/software", "/events/runners/x/logs"} {
		if resp, _ := get(t, srv, path, nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s without session: %d", path, resp.StatusCode)
		}
	}
	if resp, _ := get(t, srv, "/api/session", ck); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("session check: %d", resp.StatusCode)
	}
	// Static assets need no session; versioned URLs are cached, unversioned ones revalidated by ETag.
	resp, err := http.Get(srv.URL + assetURL("app.css"))
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("static asset: %v %v", err, resp)
	}
	resp.Body.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/static/preact.js", nil)
	req.Header.Set("If-None-Match", `"`+assetHash["preact.js"]+`"`)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNotModified {
		t.Fatalf("unversioned asset revalidation: %v %v", err, resp)
	}

	if resp := post(t, srv, "/control/pause", nil, ck, false); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("control without origin not refused: %d", resp.StatusCode)
	}
	if resp := post(t, srv, "/control/pause", nil, nil, true); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("control without session: %d", resp.StatusCode)
	}
	if resp := post(t, srv, "/control/pause", nil, ck, true); resp.StatusCode != http.StatusOK || !c.Snapshot().Paused {
		t.Fatalf("pause: %d paused=%v", resp.StatusCode, c.Snapshot().Paused)
	}
	post(t, srv, "/control/max", url.Values{"max": {"3"}}, ck, true)
	post(t, srv, "/control/resume", nil, ck, true)
	if s := c.Snapshot(); s.Paused || s.MaxRunners != 3 || !s.Capacity.Override {
		t.Fatalf("resume/max: paused=%v max=%d %+v", s.Paused, s.MaxRunners, s.Capacity)
	}
	post(t, srv, "/control/max", url.Values{"max": {"0"}}, ck, true)
	if s := c.Snapshot(); s.Capacity.Override || s.Capacity.Limit != 2 {
		t.Fatalf("max back to default: %+v", s.Capacity)
	}
	if resp := post(t, srv, "/control/max", url.Values{"max": {"x"}}, ck, true); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad max: %d", resp.StatusCode)
	}
}

// readFrame reads SSE lines up to the next event and returns its name and data.
func readFrame(t *testing.T, r *bufio.Reader) (string, string) {
	t.Helper()
	var name, data string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "" && name != "":
			return name, data
		case strings.HasPrefix(line, "event: "):
			name = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			data += line[len("data: "):]
		}
	}
}

func TestEventsStream(t *testing.T) {
	srv, c := newTestServer(t)
	ck := login(t, srv)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/events", nil)
	req.AddCookie(ck)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	r := bufio.NewReader(resp.Body)
	type frameT struct {
		Reset  bool               `json:"reset"`
		State  view               `json:"state"`
		Events []controller.Event `json:"events"`
	}
	var f frameT
	name, data := readFrame(t, r)
	if err := json.Unmarshal([]byte(data), &f); name != "state" || err != nil || !f.Reset || f.State.Capacity.Paused {
		t.Fatalf("first frame: %s %v %+v", name, err, f)
	}
	// A change is pushed at once, with the state and the new activity entry in the same frame.
	start := time.Now()
	if err := c.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	name, data = readFrame(t, r)
	f = frameT{}
	if err := json.Unmarshal([]byte(data), &f); name != "state" || err != nil || f.Reset || !f.State.Capacity.Paused {
		t.Fatalf("frame after pause: %s %v %+v", name, err, f.State.Capacity)
	}
	if len(f.Events) != 1 || !strings.Contains(f.Events[0].Text, "paused") {
		t.Fatalf("frame after pause carries events %+v", f.Events)
	}
	if f.State.Health.Title != "Paused" {
		t.Fatalf("health while paused: %+v", f.State.Health)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("change took %v to arrive", d)
	}
}

func TestLogsOfUnknownRunner(t *testing.T) {
	srv, _ := newTestServer(t)
	ck := login(t, srv)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/events/runners/nope/logs", nil)
	req.AddCookie(ck)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if name, data := readFrame(t, bufio.NewReader(resp.Body)); name != "end" || !strings.Contains(data, "no runner named nope") {
		t.Fatalf("logs of unknown runner: %s %s", name, data)
	}
}

func TestNewer(t *testing.T) {
	seq := func(n int64) int64 { return n }
	all := []int64{5, 4, 3, 2, 1} // newest first
	if got, last := newer(all, 0, true, 2, seq); len(got) != 2 || got[0] != 5 || last != 5 {
		t.Fatalf("reset: %v %d", got, last)
	}
	if got, last := newer(all, 3, false, 2, seq); len(got) != 2 || got[1] != 4 || last != 5 {
		t.Fatalf("delta: %v %d", got, last)
	}
	if got, _ := newer(all, 5, false, 2, seq); len(got) != 0 {
		t.Fatalf("nothing new: %v", got)
	}
}

func TestAPIBasicAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	for _, path := range []string{"/api/status", "/api/jobs"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.SetBasicAuth("x", testPassword)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("api %s: %v %v", path, err, resp.StatusCode)
		}
		resp.Body.Close()
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/rebuild", nil)
	req.SetBasicAuth("x", testPassword)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rebuild without X-GHA-Runners: %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestView(t *testing.T) {
	now := time.Now()
	s := controller.Status{
		Phase: "reconnecting", Problem: "EOF", ScaleSet: "gha-runners", Labels: []string{"self-hosted"},
		Paused: true, Capacity: controller.Capacity{Limit: 3, Default: 2, Override: true, Max: 10}, Image: "img:2",
		SelfTest: &controller.SelfTestRun{Image: "img:1"},
		Runners: []controller.Runner{
			{Name: "r1", Started: now, Job: &controller.Job{Name: "build", Assigned: now.Add(-time.Minute)}},
			{Name: "r2", Started: now, Finishing: now},
			{Name: "r3", Started: now, Adopted: true, AdoptedBusy: true},
			{Name: "r4", Started: now, Adopted: true},
			{Name: "r5", Started: now, ContainerID: "abc"},
		},
		Safeguards: controller.Safeguards{DiskFree: 3 << 30, MinFreeDisk: 15 << 30, DiskLow: true, StuckAfter: 10 * time.Minute,
			CheckedAt: now, Queued: []github.QueuedJob{{Name: "lint", Created: now.Add(-time.Hour)}, {Name: "new", Created: now}}},
		Update: controller.UpdateStatus{Failure: "build failed"},
		Jobs: []controller.Job{
			{Result: "succeeded", Queued: now.Add(-90 * time.Second), QueuedExact: true, Assigned: now.Add(-80 * time.Second), Finished: now},
			{Result: "failed", Queued: now.Add(-50 * time.Second), Assigned: now.Add(-20 * time.Second), Finished: now},
			{Result: "canceled", Finished: now},
			{Result: "succeeded", Finished: now.Add(-48 * time.Hour)}, // outside the 24 h window
		},
	}
	v := buildView(s, now)
	c := v.Capacity
	if c.Running != 2 || c.Finishing != 1 || c.Idle != 1 || c.Starting != 1 || c.Active != 4 || c.Limit != 3 || !c.Paused {
		t.Errorf("capacity: %+v", c)
	}
	states := map[string]string{}
	for _, r := range v.Runners {
		states[r.Name] = r.State
	}
	if states["r1"] != "running" || states["r3"] != "running" || states["r4"] != "idle" || states["r5"] != "starting" || states["r2"] != "finishing" {
		t.Errorf("runner states: %v", states)
	}
	if v.Queue.Stuck != 1 || !v.Queue.Jobs[0].Stuck || v.Queue.Jobs[1].Stuck {
		t.Errorf("queue: %+v", v.Queue)
	}
	if v.Health.Level != "error" || v.Health.Title != "Disconnected from GitHub" {
		t.Errorf("health: %+v", v.Health)
	}
	titles := map[string]bool{}
	for _, r := range v.Health.Reasons {
		titles[r.Title] = true
	}
	for _, want := range []string{"Disconnected from GitHub", "Disk low", "Paused", "1 job(s) waiting long", "Image update failed"} {
		if !titles[want] {
			t.Errorf("health lacks %q: %+v", want, v.Health.Reasons)
		}
	}
	// 24 h: 3 jobs; success counts succeeded vs failed only (cancels don't drag it down).
	// Pickup median of 10s and 30s = 20s, one of them estimated; run median of 80s and 20s = 50s.
	d := v.Day
	if d.Total != 3 || d.OK != 1 || d.Failed != 1 || d.Canceled != 1 || d.SuccessPct != 50 || d.PickupN != 2 ||
		d.PickupEstimated != 1 || d.PickupMedian != 20 || d.RunMedian != 50 {
		t.Errorf("day summary: %+v", d)
	}
	if v.Image.SelfTest == nil || v.Image.SelfTest.Image != "img:1" {
		t.Errorf("self-test image: %+v", v.Image.SelfTest)
	}
	if h := buildView(controller.Status{Phase: "running", Capacity: controller.Capacity{Limit: 2}}, now).Health; h.Level != "ok" || len(h.Reasons) != 0 {
		t.Errorf("healthy: %+v", h)
	}
	if h := buildView(controller.Status{Phase: "self-test-failed", Problem: "2 failure(s)"}, now).Health; h.Level != "error" || !strings.Contains(h.Reasons[0].Detail, "2 failure(s)") {
		t.Errorf("failed self-test: %+v", h)
	}
	if d := summarize(nil, now); d.SuccessPct != -1 {
		t.Errorf("no jobs: success %d", d.SuccessPct)
	}
}

func TestFormatting(t *testing.T) {
	for d, want := range map[time.Duration]string{42 * time.Second: "42s", 103 * time.Second: "1m 43s", 2 * time.Hour: "2h",
		3*time.Hour + 12*time.Minute + 5*time.Second: "3h 12m", 50 * time.Hour: "2d 2h"} {
		if got := human(d); got != want {
			t.Errorf("human(%v) = %q, want %q", d, got, want)
		}
	}
	rows := markdownTable("# x\n\n| Tool | Version |\n|---|---|\n| git | 2.5 |\n| gh | 2.1 |\n")
	if len(rows) != 2 || rows[0][0] != "git" || rows[1][1] != "2.1" {
		t.Fatalf("markdownTable: %v", rows)
	}
	var b bytes.Buffer
	if err := pages.ExecuteTemplate(&b, "login", map[string]any{"Error": "<x>"}); err != nil || !strings.Contains(b.String(), "&lt;x&gt;") {
		t.Fatalf("login page: %v", err)
	}
}
