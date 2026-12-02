package controller

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Event is one entry of the controller's activity log, shown live in the web UI.
type Event struct {
	Seq    int64     `json:"seq"`
	Time   time.Time `json:"time"`
	Level  string    `json:"level"` // info, warn, error
	Text   string    `json:"text"`
	Runner string    `json:"runner,omitempty"`
	Result string    `json:"result,omitempty"` // for job events: the job's result
	URL    string    `json:"url,omitempty"`
}

const (
	eventsFile = "events.jsonl"
	keepEvents = 1000
)

// loadEvents reads the activity log from the state volume (newest first in memory).
func (c *Controller) loadEvents() {
	f, err := os.Open(filepath.Join(c.cfg.StateDir, eventsFile))
	if err != nil {
		return
	}
	defer f.Close()
	var evs []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var e Event
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			evs = append(evs, e)
		}
	}
	if len(evs) > keepEvents {
		evs = evs[len(evs)-keepEvents:]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range evs { // oldest first, so sequence numbers grow with time
		c.eventSeq++
		evs[i].Seq = c.eventSeq
	}
	slices.Reverse(evs)
	c.events = evs
	c.touchLocked()
}

// event adds an entry to the activity log. It takes c.mu: never call it while holding the lock.
func (c *Controller) event(e Event) {
	if e.Level == "" {
		e.Level = "info"
	}
	e.Time = time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.eventSeq++
	e.Seq = c.eventSeq
	c.events = append([]Event{e}, c.events...)
	if len(c.events) > keepEvents {
		c.events = c.events[:keepEvents]
	}
	c.touchLocked()
	if c.cfg == nil || c.cfg.StateDir == "" {
		return
	}
	path := filepath.Join(c.cfg.StateDir, eventsFile)
	c.eventWrites++
	if c.eventWrites%200 == 0 { // rewrite with only the kept events
		tmp := path + ".tmp"
		if f, err := os.Create(tmp); err == nil {
			enc := json.NewEncoder(f)
			for i := len(c.events) - 1; i >= 0; i-- {
				_ = enc.Encode(c.events[i])
			}
			_ = f.Close()
			_ = os.Rename(tmp, path)
			return
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(e)
}

func (c *Controller) info(text string) { c.event(Event{Level: "info", Text: text}) }
func (c *Controller) warn(text string) { c.event(Event{Level: "warn", Text: text}) }

// touchLocked records that the state shown in the UI changed and wakes everyone waiting on
// Changed. Caller holds c.mu.
func (c *Controller) touchLocked() {
	if c.changed != nil {
		close(c.changed)
	}
	c.changed = make(chan struct{})
}

// Changed returns a channel that is closed at the next change of the state Snapshot returns.
func (c *Controller) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.changed == nil {
		c.changed = make(chan struct{})
	}
	return c.changed
}
