package web

import (
	"fmt"
	"slices"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/controller"
	"github.com/HeartwinJ/gha-runners/internal/github"
)

// view is everything the live UI shows, derived from one controller snapshot. All counts and
// judgements are made here, once, so no two parts of the page can disagree.
type view struct {
	Health     health         `json:"health"`
	Controller controllerView `json:"controller"`
	Capacity   capacityView   `json:"capacity"`
	Runners    []runnerView   `json:"runners"`
	Queue      queueView      `json:"queue"`
	GitHub     githubView     `json:"github"`
	Disk       diskView       `json:"disk"`
	Image      imageView      `json:"image"`
	Day        daySummary     `json:"day"`
	JobsTotal  int            `json:"jobsTotal"`
}

type health struct {
	Level   string   `json:"level"` // ok, info, warn, error
	Title   string   `json:"title"`
	Reasons []reason `json:"reasons"`
}

type reason struct {
	Level  string `json:"level"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

type controllerView struct {
	Phase      string    `json:"phase"`
	Problem    string    `json:"problem"`
	Version    string    `json:"version"`
	Since      time.Time `json:"since"`
	ScaleSet   string    `json:"scaleSet"`
	ScaleSetID int       `json:"scaleSetId"`
	Labels     []string  `json:"labels"`
}

type capacityView struct {
	Paused    bool `json:"paused"`
	Limit     int  `json:"limit"`     // runners allowed when not paused
	Default   int  `json:"default"`   // from the environment
	Override  bool `json:"override"`  // set in the UI
	Max       int  `json:"max"`       // most the UI may set
	Running   int  `json:"running"`   // runners running a job
	Starting  int  `json:"starting"`  // runners booting / waiting for their assigned job
	Idle      int  `json:"idle"`      // adopted runners without a job
	Finishing int  `json:"finishing"` // runners being removed after their job
	Active    int  `json:"active"`    // all but finishing: what counts against the limit
}

type runnerView struct {
	Name    string          `json:"name"`
	State   string          `json:"state"` // starting, running, idle, finishing
	Since   time.Time       `json:"since"` // when it entered State
	Started time.Time       `json:"started"`
	Adopted bool            `json:"adopted"`
	Job     *controller.Job `json:"job"`
	Note    string          `json:"note,omitempty"`
}

type queuedView struct {
	github.QueuedJob
	Stuck bool `json:"stuck"`
}

type queueView struct {
	Enabled    bool         `json:"enabled"`
	Jobs       []queuedView `json:"jobs"`
	CheckedAt  time.Time    `json:"checkedAt"`
	Error      string       `json:"error"`
	StuckAfter float64      `json:"stuckAfter"` // seconds
	Stuck      int          `json:"stuck"`
}

// githubView is GitHub's own count for the scale set, sent with each listener message.
type githubView struct {
	Available  int       `json:"available"`
	Acquired   int       `json:"acquired"`
	Assigned   int       `json:"assigned"`
	Running    int       `json:"running"`
	Registered int       `json:"registered"`
	Busy       int       `json:"busy"`
	Idle       int       `json:"idle"`
	At         time.Time `json:"at"`
}

type diskView struct {
	Free int64     `json:"free"` // bytes; -1 unknown
	Min  int64     `json:"min"`
	Low  bool      `json:"low"`
	At   time.Time `json:"at"`
}

type selfTestView struct {
	Image    string    `json:"image"`
	At       time.Time `json:"at"`
	Failures int       `json:"failures"`
	Duration float64   `json:"duration"` // seconds
	Output   string    `json:"output"`
	Error    string    `json:"error"`
}

type imageView struct {
	Ref           string        `json:"ref"`
	RunnerVersion string        `json:"runnerVersion"`
	Latest        string        `json:"latest"`
	AutoUpdate    bool          `json:"autoUpdate"`
	CheckedAt     time.Time     `json:"checkedAt"`
	Result        string        `json:"result"`
	Pending       bool          `json:"pending"`
	Stage         string        `json:"stage"`
	StageSince    time.Time     `json:"stageSince"`
	Failure       string        `json:"failure"`
	FailureAt     time.Time     `json:"failureAt"`
	SelfTest      *selfTestView `json:"selfTest"`
	FailedTest    *selfTestView `json:"failedTest"`
}

// daySummary describes the jobs finished in the last 24 hours. Durations are in seconds.
type daySummary struct {
	Total           int     `json:"total"`
	OK              int     `json:"ok"`
	Failed          int     `json:"failed"`
	Canceled        int     `json:"canceled"`
	SuccessPct      int     `json:"successPct"` // of succeeded + failed; -1 when there are none
	PickupMedian    float64 `json:"pickupMedian"`
	PickupN         int     `json:"pickupN"`
	PickupEstimated int     `json:"pickupEstimated"` // how many of PickupN are estimates (lower than real)
	RunMedian       float64 `json:"runMedian"`
	JobMinutes      int     `json:"jobMinutes"`
}

// resultClass groups GitHub's job results: succeeded, failed, canceled (also skipped) or unknown.
func resultClass(r string) string {
	switch r {
	case "succeeded":
		return "succeeded"
	case "canceled", "skipped":
		return "canceled"
	case "":
		return "unknown"
	}
	return "failed"
}

func buildView(st controller.Status, now time.Time) view {
	v := view{
		Controller: controllerView{Phase: st.Phase, Problem: st.Problem, Version: st.Version, Since: st.Since,
			ScaleSet: st.ScaleSet, ScaleSetID: st.ScaleSetID, Labels: st.Labels},
		Capacity: capacityView{Paused: st.Paused, Limit: st.Capacity.Limit, Default: st.Capacity.Default,
			Override: st.Capacity.Override, Max: st.Capacity.Max},
		GitHub: githubView{Available: st.Stats.TotalAvailableJobs, Acquired: st.Stats.TotalAcquiredJobs,
			Assigned: st.Stats.TotalAssignedJobs, Running: st.Stats.TotalRunningJobs, Registered: st.Stats.TotalRegisteredRunners,
			Busy: st.Stats.TotalBusyRunners, Idle: st.Stats.TotalIdleRunners, At: st.StatsAt},
		Disk:      diskView{Free: st.Safeguards.DiskFree, Min: st.Safeguards.MinFreeDisk, Low: st.Safeguards.DiskLow, At: st.Safeguards.DiskAt},
		Day:       summarize(st.Jobs, now.Add(-24*time.Hour)),
		JobsTotal: len(st.Jobs),
	}

	v.Runners = make([]runnerView, 0, len(st.Runners))
	for _, r := range st.Runners {
		rv := runnerView{Name: r.Name, Started: r.Started, Adopted: r.Adopted, Job: r.Job, Since: r.Started}
		switch {
		case !r.Finishing.IsZero():
			rv.State, rv.Since = "finishing", r.Finishing
			v.Capacity.Finishing++
		case r.Job != nil:
			rv.State = "running"
			if !r.Job.Assigned.IsZero() {
				rv.Since = r.Job.Assigned
			}
			v.Capacity.Running++
		case r.Adopted && r.AdoptedBusy:
			rv.State, rv.Note = "running", "job from before the controller restarted"
			v.Capacity.Running++
		case r.Adopted:
			rv.State, rv.Note = "idle", "from before the controller restarted; waiting for a job"
			v.Capacity.Idle++
		default:
			rv.State = "starting"
			if r.ContainerID == "" {
				rv.Note = "creating container"
			} else {
				rv.Note = "booting; GitHub assigns its job when it is ready"
			}
			v.Capacity.Starting++
		}
		v.Runners = append(v.Runners, rv)
	}
	v.Capacity.Active = v.Capacity.Running + v.Capacity.Starting + v.Capacity.Idle

	sg := st.Safeguards
	v.Queue = queueView{Enabled: !sg.CheckedAt.IsZero() || sg.CheckError != "", CheckedAt: sg.CheckedAt, Error: sg.CheckError,
		StuckAfter: sg.StuckAfter.Seconds(), Jobs: make([]queuedView, 0, len(sg.Queued))}
	for _, j := range sg.Queued {
		stuck := sg.StuckAfter > 0 && now.Sub(j.Created) >= sg.StuckAfter
		if stuck {
			v.Queue.Stuck++
		}
		v.Queue.Jobs = append(v.Queue.Jobs, queuedView{QueuedJob: j, Stuck: stuck})
	}
	slices.SortFunc(v.Queue.Jobs, func(a, b queuedView) int { return a.Created.Compare(b.Created) })

	u := st.Update
	v.Image = imageView{Ref: st.Image, RunnerVersion: u.RunnerVersion, Latest: u.Latest, AutoUpdate: u.Enabled,
		CheckedAt: u.CheckedAt, Result: u.Result, Pending: u.Pending, Stage: u.Stage, StageSince: u.StageSince,
		Failure: u.Failure, FailureAt: u.FailureAt, SelfTest: selfTest(st.SelfTest), FailedTest: selfTest(u.FailedTest)}

	v.Health = judge(st, v)
	return v
}

func selfTest(r *controller.SelfTestRun) *selfTestView {
	if r == nil {
		return nil
	}
	return &selfTestView{Image: r.Image, At: r.At, Failures: r.Failures, Duration: r.Duration.Seconds(), Output: r.Output, Error: r.Error}
}

// judge decides the overall health and lists every reason it is not plainly healthy.
func judge(st controller.Status, v view) health {
	var rs []reason
	add := func(level, title, detail string) { rs = append(rs, reason{level, title, detail}) }
	switch st.Phase {
	case "stopped":
		add("error", "Controller stopped", st.Problem)
	case "reconnecting":
		add("error", "Disconnected from GitHub", "No new jobs arrive until the connection is back; retrying. "+st.Problem)
	case "starting", "connecting":
		add("info", "Starting", "Connecting to GitHub.")
	case "self-test-failed":
		add("error", "Self-test failed", "No runners start until the runner image passes; it is retried automatically. "+st.Problem)
	case "draining":
		add("info", "Finishing jobs", "The labels changed: the scale set is recreated when the running jobs are done.")
	case "self-test":
		add("info", "Self-testing the runner image", "Runners start once it passes.")
	}
	if st.ImageMissing {
		add("error", "Runner image missing", st.Image+" was deleted from the host. No new runners start until it is replaced, which is tried automatically.")
	}
	if v.Disk.Low {
		add("error", "Disk low", fmt.Sprintf("%s free, minimum %s. No new runners start; jobs wait in the queue.", gib(v.Disk.Free), gib(v.Disk.Min)))
	}
	if st.Paused {
		add("warn", "Paused", "No new jobs are taken; running jobs finish.")
	}
	if v.Queue.Stuck > 0 {
		detail := fmt.Sprintf("Waiting longer than %s.", human(time.Duration(v.Queue.StuckAfter)*time.Second))
		if v.Capacity.Active >= v.Capacity.Limit && !st.Paused {
			detail += fmt.Sprintf(" All %d runner slots are in use.", v.Capacity.Limit)
		}
		add("warn", fmt.Sprintf("%d job(s) waiting long", v.Queue.Stuck), detail)
	}
	if v.Queue.Error != "" {
		add("warn", "Queue check failing", "The waiting list may be out of date: "+v.Queue.Error)
	}
	if v.Image.Failure != "" {
		add("warn", "Image update failed", "Runners stay on the current image. "+v.Image.Failure)
	}
	h := health{Level: "ok", Title: "Healthy", Reasons: rs}
	rank := map[string]int{"ok": 0, "info": 1, "warn": 2, "error": 3}
	for _, r := range rs {
		if rank[r.Level] > rank[h.Level] {
			h.Level, h.Title = r.Level, r.Title
		}
	}
	if h.Level == "ok" && len(rs) == 0 {
		h.Reasons = []reason{}
	}
	return h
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
		switch resultClass(j.Result) {
		case "succeeded":
			d.OK++
		case "canceled":
			d.Canceled++
		case "failed":
			d.Failed++
		}
		if !j.Queued.IsZero() && !j.Assigned.IsZero() {
			queue = append(queue, max(j.Assigned.Sub(j.Queued), 0))
			if !j.QueuedExact {
				d.PickupEstimated++
			}
		}
		if !j.Assigned.IsZero() {
			r := max(j.Finished.Sub(j.Assigned), 0)
			run = append(run, r)
			total += r
		}
	}
	d.SuccessPct = -1
	if n := d.OK + d.Failed; n > 0 {
		d.SuccessPct = d.OK * 100 / n
	}
	d.PickupN = len(queue)
	d.PickupMedian, d.RunMedian = median(queue).Seconds(), median(run).Seconds()
	d.JobMinutes = int(total.Minutes() + 0.5)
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

func gib(b int64) string {
	if b < 0 {
		return "unknown"
	}
	return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
}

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
