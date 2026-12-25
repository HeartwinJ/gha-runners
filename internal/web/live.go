package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/controller"
)

const (
	// coalesce groups bursts of changes (a job message touches several things) into one frame.
	coalesce = 100 * time.Millisecond
	// recompute re-derives the view even without a change: some of it depends on the clock
	// (stuck jobs, the 24 h window). A frame is sent only if something actually differs.
	recompute = 5 * time.Second
	// heartbeat keeps proxies (Cloudflare closes idle connections after 100 s) from dropping the stream.
	heartbeat = 20 * time.Second
	// initialJobs and initialEvents are sent on connect; later frames carry only new ones.
	initialJobs   = 200
	initialEvents = 200
)

// frame is one message of the live stream. State is always complete; Jobs and Events hold the
// entries newer than the previous frame (all of them, up to a limit, when Reset is set).
type frame struct {
	Now    time.Time          `json:"now"`
	State  json.RawMessage    `json:"state"`
	Reset  bool               `json:"reset,omitempty"`
	Jobs   []controller.Job   `json:"jobs,omitempty"`
	Events []controller.Event `json:"events,omitempty"`
}

// sse prepares a Server-Sent Events response.
func sse(w http.ResponseWriter) (*http.ResponseController, bool) {
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("retry: 2000\n\n"))
	return rc, rc.Flush() == nil
}

func writeEvent(w http.ResponseWriter, rc *http.ResponseController, name string, data []byte) error {
	var b bytes.Buffer
	b.WriteString("event: " + name + "\n")
	for _, line := range bytes.Split(data, []byte("\n")) {
		b.WriteString("data: ")
		b.Write(line)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	if _, err := w.Write(b.Bytes()); err != nil {
		return err
	}
	return rc.Flush()
}

// events streams the whole UI state: a frame on connect, then one per change.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	rc, ok := sse(w)
	if !ok {
		return
	}
	ctx := r.Context()
	var lastState []byte
	var lastJob, lastEvent int64
	first := true
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
	tick := time.NewTicker(recompute)
	defer tick.Stop()
	expires := time.NewTimer(time.Until(s.sessionExpiry(r)))
	defer expires.Stop()
	for {
		changed := s.c.Changed() // before the snapshot, so no change between the two is missed
		st := s.c.Snapshot()
		now := time.Now()
		state, err := json.Marshal(buildView(st, now))
		if err != nil {
			s.log.Error("live state", "error", err)
			return
		}
		f := frame{Now: now, State: state, Reset: first}
		f.Jobs, lastJob = newer(st.Jobs, lastJob, first, initialJobs, func(j controller.Job) int64 { return j.Seq })
		f.Events, lastEvent = newer(st.Events, lastEvent, first, initialEvents, func(e controller.Event) int64 { return e.Seq })
		if first || !bytes.Equal(state, lastState) || len(f.Jobs) > 0 || len(f.Events) > 0 {
			b, _ := json.Marshal(f)
			if writeEvent(w, rc, "state", b) != nil {
				return
			}
			lastState, first = state, false
		}
		select {
		case <-ctx.Done():
			return
		case <-expires.C:
			_ = writeEvent(w, rc, "expired", []byte("{}"))
			return
		case <-beat.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil || rc.Flush() != nil {
				return
			}
		case <-tick.C:
		case <-changed:
			if !sleep(ctx, coalesce) {
				return
			}
		}
	}
}

// newer returns the entries (newest first) with a sequence number above last, and the new last.
// On a reset it returns up to limit of the newest.
func newer[T any](all []T, last int64, reset bool, limit int, seq func(T) int64) ([]T, int64) {
	if len(all) == 0 {
		return nil, last
	}
	top := seq(all[0])
	if reset {
		return all[:min(limit, len(all))], top
	}
	n := 0
	for n < len(all) && seq(all[n]) > last {
		n++
	}
	if top < last { // renumbered (cannot happen within one process, but never send nothing forever)
		return nil, top
	}
	return all[:n], top
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// runnerLogs streams a runner container's output: the last lines, then new ones as they come,
// and an "end" event when the container stops or isn't there.
func (s *server) runnerLogs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	rc, ok := sse(w)
	if !ok {
		return
	}
	ctx := r.Context()
	end := func(msg string) {
		b, _ := json.Marshal(map[string]string{"message": msg})
		_ = writeEvent(w, rc, "end", b)
	}
	logs, err := s.c.FollowRunnerLogs(ctx, name, 500)
	if err != nil {
		end(err.Error())
		return
	}
	defer logs.Close()
	lines := make(chan string, 256)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(logs)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
	expires := time.NewTimer(time.Until(s.sessionExpiry(r)))
	defer expires.Stop()
	var batch []string
	flush := func() bool {
		if len(batch) == 0 {
			return true
		}
		b, _ := json.Marshal(batch)
		batch = batch[:0]
		return writeEvent(w, rc, "lines", b) == nil
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-expires.C:
			end("Signed out: the session expired.")
			return
		case <-beat.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil || rc.Flush() != nil {
				return
			}
		case line, ok := <-lines:
			if !ok {
				if flush() {
					end(fmt.Sprintf("The container of %s stopped; it is removed after its job. Step logs are on GitHub.", name))
				}
				return
			}
			batch = append(batch, strings.TrimRight(line, "\r"))
			// Send what has arrived so far, without waiting for more.
			for more := true; more && len(batch) < 500; {
				select {
				case l, ok := <-lines:
					if !ok { // closed: the outer loop sees it next and sends "end"
						more = false
						break
					}
					batch = append(batch, strings.TrimRight(l, "\r"))
				default:
					more = false
				}
			}
			if !flush() {
				return
			}
		}
	}
}
