// Package controller registers a runner scale set with GitHub and starts one single-use runner
// container per assigned job.
package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/HeartwinJ/gha-runners/internal/config"
	"github.com/HeartwinJ/gha-runners/internal/github"
	"github.com/HeartwinJ/gha-runners/internal/runners"
)

// Version is set at build time.
var Version = "dev"

// Controller owns the scale set, its message session and the runner containers.
type Controller struct {
	cfg    *config.Config
	log    *slog.Logger
	docker *runners.Docker
	gh     *scaleset.Client
	rest   *github.Client // stuck-job check

	mu            sync.Mutex
	status        Status
	runners       map[string]*Runner // by runner name
	jobs          []Job              // most recent first
	scaleSetID    int
	lastStats     *scaleset.RunnerScaleSetStatistic
	slotFreed     time.Time             // last time a runner stopped counting as active (see slotFreeLongEnough)
	queuedAt      map[string]queuedTime // by job key: when the job was queued (see noteQueued)
	safe          Safeguards
	image         string // runner image new runners start from
	missingImage  string // the image last found missing (see imageMissingLocked)
	update        UpdateStatus
	rebuildNow    chan struct{}
	imageCheck    chan struct{} // asks imageLoop for an early check
	keepMu        sync.Mutex    // serializes keepActive
	settings      Settings
	listener      *listener.Listener
	historyWrites int
	jobSeq        int64
	events        []Event // activity log, most recent first
	eventSeq      int64
	eventWrites   int
	changed       chan struct{} // closed and replaced on every change (see touchLocked)
	queueRecheck  chan struct{} // asks watchQueue for an early check
	software      string        // cached SOFTWARE.md of softwareFor
	softwareFor   string
}

// Runner is one runner container started by the controller.
type Runner struct {
	Name        string
	ContainerID string
	Started     time.Time
	Job         *Job
	Finishing   time.Time // set when its job completed; the container is being removed
	Adopted     bool      // started by an earlier controller run; its job (if any) is unknown here
	AdoptedBusy bool      // adopted while running a job (which job is unknown)
}

// Job is a job handled by one of our runners.
type Job struct {
	Seq                                  int64 // grows by one per recorded job (renumbered at start)
	Repo, Workflow, Name, Runner, Result string
	URL                                  string // the workflow run on GitHub
	Queued, Assigned, Finished           time.Time
	QueuedExact                          bool // Queued is GitHub's queue time, not an estimate (see noteQueued)
}

// SelfTestRun is a self-test of one image.
type SelfTestRun struct {
	Image string
	At    time.Time
	runners.SelfTestResult
	Error string // the self-test could not run
}

// Status is the controller state shown on the status page.
type Status struct {
	Phase      string // starting, self-test, self-test-failed, connecting, draining, running, reconnecting, stopped
	Problem    string
	ScaleSet   string
	ScaleSetID int
	Labels     []string
	MaxRunners int // current limit (0 while paused)
	Paused     bool
	Capacity   Capacity
	Image      string
	// The active image was deleted from the host; no runners start until it is replaced.
	ImageMissing bool
	SelfTest     *SelfTestRun // of the active image (nil: not run)
	Stats        scaleset.RunnerScaleSetStatistic
	StatsAt      time.Time // when GitHub last sent Stats
	Runners      []Runner
	Jobs         []Job
	Events       []Event
	Safeguards   Safeguards
	Update       UpdateStatus
	Since        time.Time
	Version      string
}

// Capacity describes the runner limit independent of pausing.
type Capacity struct {
	Limit    int  // runners allowed when not paused
	Default  int  // GHA_RUNNERS_MAX_RUNNERS
	Override bool // Limit was set in the web UI
	Max      int  // MaxRunnersLimit: the most the UI may set
}

// New creates a controller; nothing is contacted until Run.
func New(cfg *config.Config, log *slog.Logger) (*Controller, error) {
	d, err := runners.New(cfg)
	if err != nil {
		return nil, err
	}
	gh, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
		GitHubConfigURL: cfg.GitHubURL,
		GitHubAppAuth: scaleset.GitHubAppAuth{
			ClientID:       cfg.AppClientID,
			InstallationID: cfg.AppInstallationID,
			PrivateKey:     cfg.AppPrivateKey,
		},
		SystemInfo: scaleset.SystemInfo{System: "gha-runners", Version: Version},
	})
	if err != nil {
		return nil, fmt.Errorf("github client: %w", err)
	}
	rest, err := github.New(cfg.GitHubURL, cfg.AppClientID, cfg.AppInstallationID, cfg.AppPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("github REST client: %w", err)
	}
	return &Controller{
		cfg: cfg, log: log, docker: d, gh: gh, rest: rest,
		safe:    Safeguards{DiskFree: -1, MinFreeDisk: cfg.MinFreeDisk, StuckAfter: cfg.StuckAfter},
		runners: map[string]*Runner{}, queuedAt: map[string]queuedTime{}, rebuildNow: make(chan struct{}, 1), imageCheck: make(chan struct{}, 1),
		queueRecheck: make(chan struct{}, 1), changed: make(chan struct{}),
		status: Status{Phase: "starting", ScaleSet: cfg.ScaleSetName, Labels: cfg.Labels,
			MaxRunners: cfg.MaxRunners, Image: cfg.Image, Since: time.Now(), Version: Version},
	}, nil
}

// Run prepares the host, registers the scale set and serves jobs until ctx is cancelled.
// It returns an error only if the controller cannot work at all; the status page keeps showing why.
func (c *Controller) Run(ctx context.Context) error {
	if err := c.run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		c.setPhase("stopped", err.Error())
		c.alert("error", "controller stopped, no jobs are taken until it is restarted: "+err.Error())
		return err
	}
	return nil
}

func (c *Controller) run(ctx context.Context) error {
	c.loadSettings()
	c.loadHistory()
	c.loadEvents()
	c.info("controller " + Version + " started")
	c.mu.Lock()
	c.syncSettingsLocked()
	c.mu.Unlock()
	c.loadActiveImage(ctx)
	if err := c.docker.Preflight(ctx, c.activeImage()); err != nil {
		return err
	}
	c.keepActive(ctx)
	if err := c.docker.CleanupHelpers(ctx); err != nil {
		return fmt.Errorf("remove old helper containers: %w", err)
	}
	if err := c.adoptRunners(ctx); err != nil {
		return err
	}

	if c.cfg.SelfTest {
		if err := c.passSelfTest(ctx); err != nil {
			return err
		}
	}

	ss, err := c.registerScaleSet(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.scaleSetID = ss.ID
	c.status.ScaleSetID = ss.ID
	c.touchLocked()
	c.mu.Unlock()
	c.gh.SetSystemInfo(scaleset.SystemInfo{System: "gha-runners", Version: Version, ScaleSetID: ss.ID})
	c.setPhase("connecting", "")

	c.updateDisk()
	go c.diskLoop(ctx)
	go c.reapLoop(ctx)
	go c.watchQueue(ctx)
	go c.updateLoop(ctx)
	go c.imageLoop(ctx)
	return c.listen(ctx, ss.ID)
}

// Waits between self-tests while the image fails: a registry or network problem passes by itself.
const (
	selfTestRetryMin = time.Minute
	selfTestRetryMax = 30 * time.Minute
)

// passSelfTest runs the active image's self-test until it passes; no runners start before that.
// It alerts at the first failure only. An error means ctx ended.
func (c *Controller) passSelfTest(ctx context.Context) error {
	img := c.activeImage()
	wait := selfTestRetryMin
	for attempt := 1; ; attempt++ {
		c.setPhase("self-test", "")
		problem := c.selfTest(ctx, img)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if problem == "" {
			if attempt > 1 {
				c.alert("info", "self-test of "+img+" passes now; taking jobs")
			}
			return nil
		}
		c.setPhase("self-test-failed", problem+"; next try "+time.Now().Add(wait).UTC().Format("15:04 MST"))
		msg := "self-test of " + img + ": " + problem + "; no runners start until it passes (next try in " + wait.String() + ")"
		if attempt == 1 {
			c.alert("error", msg)
		} else {
			c.log.Error(msg)
			c.event(Event{Level: "error", Text: msg})
		}
		if !sleep(ctx, wait) {
			return ctx.Err()
		}
		wait = min(wait*2, selfTestRetryMax)
	}
}

// selfTest runs one self-test, records it for the status page and returns what is wrong ("" = passed).
func (c *Controller) selfTest(ctx context.Context, img string) string {
	c.log.Info("running runner image self-test", "image", img)
	res, err := c.docker.SelfTest(ctx, img)
	run := &SelfTestRun{Image: img, At: time.Now(), SelfTestResult: res}
	if err != nil {
		run.Error = err.Error()
	}
	c.mu.Lock()
	c.status.SelfTest = run
	c.touchLocked()
	c.mu.Unlock()
	if err != nil {
		return "could not run: " + err.Error()
	}
	if res.Failures != 0 {
		for _, line := range strings.Split(res.Output, "\n") {
			if strings.Contains(line, "FAIL") {
				c.log.Error("self-test", "check", strings.TrimSpace(line))
			}
		}
		return fmt.Sprintf("%d failure(s)", res.Failures)
	}
	c.log.Info("self-test passed", "duration", res.Duration.Round(time.Second))
	c.info("self-test of " + img + " passed in " + res.Duration.Round(time.Second).String())
	return ""
}

// registerScaleSet calls ensureScaleSet until it succeeds. GitHub or the network may be down when the
// controller starts (e.g. right after a host reboot); that must not stop it for good.
func (c *Controller) registerScaleSet(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
	c.setPhase("connecting", "")
	backoff := 5 * time.Second
	for {
		ss, err := c.ensureScaleSet(ctx)
		if err == nil {
			return ss, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.log.Error("registering the scale set failed; retrying", "error", err, "in", backoff)
		c.setPhase("reconnecting", err.Error())
		c.event(Event{Level: "error", Text: "registering the scale set failed (" + err.Error() + "); retrying in " + backoff.String()})
		if !sleep(ctx, backoff) {
			return nil, ctx.Err()
		}
		backoff = min(backoff*2, 2*time.Minute)
	}
}

// sleep waits for d; it reports false if ctx ended first.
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

// ensureScaleSet reuses the scale set if it exists with the configured labels. Labels can't be
// changed on an existing scale set (actions/scaleset#140), so a label change recreates it, once
// the jobs still running on it are done; queued jobs wait for the new scale set.
func (c *Controller) ensureScaleSet(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
	groupID := 1
	if !strings.EqualFold(c.cfg.RunnerGroup, scaleset.DefaultRunnerGroup) {
		g, err := c.gh.GetRunnerGroupByName(ctx, c.cfg.RunnerGroup)
		if err != nil {
			return nil, fmt.Errorf("runner group %q: %w", c.cfg.RunnerGroup, err)
		}
		groupID = g.ID
	}
	want := make([]scaleset.Label, 0, len(c.cfg.Labels))
	for _, l := range c.cfg.Labels {
		want = append(want, scaleset.Label{Name: l})
	}
	existing, err := c.gh.GetRunnerScaleSet(ctx, groupID, c.cfg.ScaleSetName)
	if err != nil {
		return nil, fmt.Errorf("look up scale set %q (check the GitHub App settings and %sGITHUB_URL): %w", c.cfg.ScaleSetName, "GHA_RUNNERS_", err)
	}
	if existing != nil {
		if sameLabels(existing.Labels, want) {
			c.log.Info("using existing scale set", "name", existing.Name, "id", existing.ID)
			return existing, nil
		}
		c.log.Warn("scale set labels changed; recreating it", "name", existing.Name, "had", labelNames(existing.Labels), "want", c.cfg.Labels)
		if err := c.drain(ctx); err != nil {
			return nil, err
		}
		if err := c.gh.DeleteRunnerScaleSet(ctx, existing.ID); err != nil {
			return nil, fmt.Errorf("delete scale set to change its labels: %w", err)
		}
	}
	created, err := c.gh.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name: c.cfg.ScaleSetName, RunnerGroupID: groupID, Labels: want,
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	})
	if err != nil {
		return nil, fmt.Errorf("create scale set %q: %w", c.cfg.ScaleSetName, err)
	}
	c.log.Info("created scale set", "name", created.Name, "id", created.ID, "labels", c.cfg.Labels)
	return created, nil
}

// listen keeps a message session open and hands messages to Scale, reconnecting with backoff.
func (c *Controller) listen(ctx context.Context, scaleSetID int) error {
	owner, _ := os.Hostname()
	backoff := 5 * time.Second
	connectedOnce := false
	for {
		err := func() error {
			sess, err := c.gh.MessageSessionClient(ctx, scaleSetID, owner)
			if err != nil {
				return fmt.Errorf("open message session: %w", err)
			}
			defer func() { _ = sess.Close(context.WithoutCancel(ctx)) }()
			c.mu.Lock()
			maxRunners := c.maxRunnersLocked()
			c.mu.Unlock()
			l, err := listener.New(sess, listener.Config{ScaleSetID: scaleSetID, MaxRunners: maxRunners, Logger: c.log.WithGroup("listener")})
			if err != nil {
				return err
			}
			c.setListener(l)
			defer c.setListener(nil)
			c.setPhase("running", "")
			if connectedOnce {
				c.info("reconnected to GitHub")
			} else {
				c.info("connected to GitHub; listening for jobs")
			}
			connectedOnce = true
			backoff = 5 * time.Second
			return l.Run(ctx, &scaler{c: c, sess: sess})
		}()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.log.Error("listener stopped; reconnecting", "error", err, "in", backoff)
		c.setPhase("reconnecting", err.Error())
		c.event(Event{Level: "error", Text: "lost the GitHub connection (" + err.Error() + "); retrying in " + backoff.String()})
		if !sleep(ctx, backoff) {
			return ctx.Err()
		}
		backoff = min(backoff*2, 2*time.Minute)
	}
}

type scaler struct {
	c    *Controller
	sess *scaleset.MessageSessionClient
}

// Scale is called by the listener once per poll; see listener.Scaler. It must be idempotent.
func (s *scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	c := s.c
	if msg != nil {
		if len(msg.JobAvailableMessages) > 0 {
			ids := make([]int64, 0, len(msg.JobAvailableMessages))
			for _, j := range msg.JobAvailableMessages {
				c.noteQueued(&j.JobMessageBase, time.Now())
				ids = append(ids, j.RunnerRequestID)
			}
			if _, err := s.sess.AcquireJobs(ctx, ids); err != nil {
				return fmt.Errorf("acquire jobs: %w", err)
			}
		}
		for _, j := range msg.JobAssignedMessages {
			c.noteQueued(&j.JobMessageBase, time.Time{})
		}
		for _, j := range msg.JobStartedMessages {
			c.noteQueued(&j.JobMessageBase, time.Time{})
			c.jobStarted(j)
		}
		for _, j := range msg.JobCompletedMessages {
			c.jobCompleted(ctx, j)
		}
		if len(msg.JobAvailableMessages)+len(msg.JobStartedMessages)+len(msg.JobCompletedMessages) > 0 {
			c.requestQueueCheck()
		}
		if msg.Statistics != nil {
			c.mu.Lock()
			c.lastStats = msg.Statistics
			c.status.Stats = *msg.Statistics
			c.status.StatsAt = time.Now()
			c.touchLocked()
			c.mu.Unlock()
		}
	}
	// A runner that can't be started must not fail the message: the listener would drop the GitHub
	// session and get the same message again, recording its completed jobs twice. The next poll (at
	// most about a minute away) tries again.
	if err := c.reconcile(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.log.Error("start runners; will retry", "error", err)
	}
	return nil
}

// reconcile starts runners until there is one per assigned job (up to MaxRunners).
func (c *Controller) reconcile(ctx context.Context) error {
	c.mu.Lock()
	want, have := 0, c.activeRunnersLocked()
	if c.lastStats != nil {
		want = min(c.maxRunnersLocked(), c.lastStats.TotalAssignedJobs)
	}
	ssID, imageMissing := c.scaleSetID, c.imageMissingLocked()
	c.mu.Unlock()
	if have < want && imageMissing {
		return nil // jobs wait in the queue until imageLoop has replaced the image
	}
	if have < want && c.diskLow() {
		return nil // jobs wait in the queue until disk space is freed (alerted by updateDisk)
	}
	for ; have < want; have++ {
		name := c.cfg.ScaleSetName + "-" + randomHex(4)
		jit, err := c.gh.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name, WorkFolder: "_work"}, ssID)
		if err != nil {
			c.event(Event{Level: "error", Text: "registering a new runner with GitHub failed (will retry): " + err.Error()})
			return fmt.Errorf("generate JIT config: %w", err)
		}
		// Track the runner before its container exists, so the reaper never sees an untracked new runner.
		r := &Runner{Name: name, Started: time.Now()}
		c.mu.Lock()
		c.runners[name] = r
		c.touchLocked()
		c.mu.Unlock()
		id, err := c.docker.StartRunner(ctx, c.activeImage(), name, jit.EncodedJITConfig)
		if err != nil {
			c.mu.Lock()
			delete(c.runners, name)
			c.touchLocked()
			c.mu.Unlock()
			c.removeRegistration(context.WithoutCancel(ctx), name)
			c.event(Event{Level: "error", Runner: name, Text: "runner " + name + " could not start: " + err.Error()})
			c.checkImage(ctx)
			return err
		}
		c.mu.Lock()
		r.ContainerID = id
		c.touchLocked()
		c.mu.Unlock()
		c.event(Event{Runner: name, Text: "runner " + name + " started for an assigned job"})
		c.log.Info("runner started", "runner", name, "container", id[:12], "running", have+1, "want", want)
	}
	return nil
}

// jobKeys identifies a job across its messages: by job ID, and by runner request ID when set.
// Not every message type carries both (in practice JobStarted and JobCompleted arrive without a
// runner request ID), so a job is remembered under each key it has and looked up by any of them.
func jobKeys(b *scaleset.JobMessageBase) []string {
	var keys []string
	if b.JobID != "" {
		keys = append(keys, "job:"+b.JobID)
	}
	if b.RunnerRequestID != 0 {
		keys = append(keys, "req:"+strconv.FormatInt(b.RunnerRequestID, 10))
	}
	return keys
}

// noteQueued remembers when a job was queued, from the first message about it (JobAvailable, then
// JobAssigned or JobStarted). GitHub's JobCompleted messages carry no queue time, and the others
// don't always either; then the scale-set assign time is used, else arrived (the arrival time of a
// JobAvailable message; zero for later messages, which arrive after the job was assigned).
func (c *Controller) noteQueued(b *scaleset.JobMessageBase, arrived time.Time) {
	c.log.Debug("job message", "type", b.MessageType, "jobId", b.JobID, "runnerRequestId", b.RunnerRequestID,
		"queueTime", b.QueueTime, "scaleSetAssignTime", b.ScaleSetAssignTime)
	keys := jobKeys(b)
	q := queuedTime{t: b.QueueTime, exact: true}
	if q.t.IsZero() {
		q = queuedTime{t: b.ScaleSetAssignTime}
	}
	if q.t.IsZero() {
		q.t = arrived
	}
	if len(keys) == 0 || q.t.IsZero() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queuedAt) >= maxQueuedAt { // jobs whose completion was never seen (e.g. cancelled before a runner)
		for k, old := range c.queuedAt {
			if time.Since(old.t) > 24*time.Hour {
				delete(c.queuedAt, k)
			}
		}
	}
	for _, k := range keys {
		if old, ok := c.queuedAt[k]; !ok || (q.exact && !old.exact) {
			c.queuedAt[k] = q
		}
	}
}

// queuedTime is when a job was queued; exact if GitHub said so, else an estimate that is later than
// the real queue time (the scale-set assign time or when the controller heard of the job).
type queuedTime struct {
	t     time.Time
	exact bool
}

// maxQueuedAt bounds the queue-time map; older entries are dropped when it is full.
const maxQueuedAt = 2000

// queueTime is the job's queue time from the message, else from noteQueued (zero if unknown).
// done forgets the job.
func (c *Controller) queueTime(b *scaleset.JobMessageBase, done bool) queuedTime {
	c.mu.Lock()
	defer c.mu.Unlock()
	var t queuedTime
	for _, k := range jobKeys(b) {
		if q, ok := c.queuedAt[k]; ok && (t.t.IsZero() || (q.exact && !t.exact)) {
			t = q
		}
		if done {
			delete(c.queuedAt, k)
		}
	}
	if !b.QueueTime.IsZero() {
		return queuedTime{t: b.QueueTime, exact: true}
	}
	return t
}

func (c *Controller) jobStarted(j *scaleset.JobStarted) {
	queued := c.queueTime(&j.JobMessageBase, false) // takes c.mu itself, so before locking
	c.mu.Lock()
	job := &Job{Repo: j.OwnerName + "/" + j.RepositoryName, Workflow: workflowName(j.JobWorkflowRef), Name: j.JobDisplayName,
		Runner: j.RunnerName, Queued: queued.t, QueuedExact: queued.exact, Assigned: j.RunnerAssignTime,
		URL: c.jobURL(j.OwnerName, j.RepositoryName, j.WorkflowRunID)}
	if job.Assigned.IsZero() {
		job.Assigned = time.Now()
	}
	if r, ok := c.runners[j.RunnerName]; ok {
		r.Job = job
	}
	c.touchLocked()
	c.mu.Unlock()
	c.log.Info("job started", "repo", job.Repo, "job", job.Name, "runner", j.RunnerName, "waited", between(job.Queued, job.Assigned))
	c.event(Event{Runner: j.RunnerName, URL: job.URL, Text: job.Repo + " · " + job.Name + " started on " + j.RunnerName})
}

func (c *Controller) jobCompleted(ctx context.Context, j *scaleset.JobCompleted) {
	queued := c.queueTime(&j.JobMessageBase, true)
	job := Job{Repo: j.OwnerName + "/" + j.RepositoryName, Workflow: workflowName(j.JobWorkflowRef), Name: j.JobDisplayName,
		Runner: j.RunnerName, Result: j.Result, Queued: queued.t, QueuedExact: queued.exact, Assigned: j.RunnerAssignTime, Finished: j.FinishTime,
		URL: c.jobURL(j.OwnerName, j.RepositoryName, j.WorkflowRunID)}
	if job.Finished.IsZero() {
		job.Finished = time.Now()
	}
	c.mu.Lock()
	r, ok := c.runners[j.RunnerName]
	var containerID string
	if ok {
		containerID = r.ContainerID
		r.Finishing = time.Now()
		c.slotFreed = r.Finishing
		if job.Assigned.IsZero() && r.Job != nil {
			job.Assigned = r.Job.Assigned
		}
	}
	c.recordJobLocked(job) // with the runner change, so no snapshot shows the job both running and done
	c.touchLocked()
	c.mu.Unlock()
	c.log.Info("job completed", "repo", job.Repo, "job", job.Name, "result", job.Result, "runner", j.RunnerName,
		"duration", between(job.Assigned, job.Finished))
	ran := ""
	if !job.Assigned.IsZero() {
		ran = " in " + between(job.Assigned, job.Finished)
	}
	result := job.Result
	if result == "" {
		result = "finished (result unknown)"
	}
	c.event(Event{Runner: j.RunnerName, Result: job.Result, URL: job.URL, Text: job.Repo + " · " + job.Name + " " + result + ran})
	if ok {
		// In the background, so other messages aren't held up while the runner shuts down.
		go c.retire(context.WithoutCancel(ctx), j.RunnerName, containerID)
	}
}

// retireGrace is how long a runner may take to exit on its own after its job (it stops its inner
// Docker engine first); after that it is removed by force. retireStale is when the reaper takes over.
const (
	retireGrace = time.Minute
	retireStale = 3 * time.Minute
)

// retire waits for a finished runner's container to exit, removes it with its storage and stops
// tracking it. On failure the runner stays tracked, and the reaper retries after retireStale.
func (c *Controller) retire(ctx context.Context, name, containerID string) {
	if containerID != "" {
		if !c.docker.WaitExit(ctx, containerID, retireGrace) {
			c.log.Warn("runner did not exit after its job; removing it by force", "runner", name)
			c.event(Event{Level: "warn", Runner: name, Text: "runner " + name + " did not exit after its job; removing it by force"})
		}
		if err := c.docker.Remove(ctx, containerID); err != nil {
			c.log.Warn("remove runner container; will retry", "runner", name, "error", err)
			c.event(Event{Level: "warn", Runner: name, Text: "removing runner " + name + " failed (will retry): " + err.Error()})
			return
		}
	}
	c.mu.Lock()
	delete(c.runners, name)
	c.touchLocked()
	c.mu.Unlock()
}

// activeRunnersLocked counts runners that have not finished their job. Caller holds c.mu.
func (c *Controller) activeRunnersLocked() int {
	n := 0
	for _, r := range c.runners {
		if r.Finishing.IsZero() {
			n++
		}
	}
	return n
}

// drainEvery is how often drain looks whether the runners' jobs have finished.
const drainEvery = 15 * time.Second

// drain waits until no runner of an earlier controller run is still working, because deleting the
// scale set under them could break their jobs. Idle runners are removed.
func (c *Controller) drain(ctx context.Context) error {
	for first := true; ; first = false {
		list, err := c.docker.List(ctx)
		if err != nil {
			return fmt.Errorf("list runner containers: %w", err)
		}
		busy := 0
		for _, ct := range list {
			if ct.State != "running" {
				continue // finished; the reaper removes it
			}
			// GitHub refuses to unregister a runner that has a job.
			if c.docker.RunnerBusy(ctx, ct.ID) || !c.removeRegistration(ctx, ct.RunnerName) {
				busy++
				continue
			}
			if err := c.docker.Remove(ctx, ct.ID); err != nil {
				return fmt.Errorf("remove idle runner %s: %w", ct.RunnerName, err)
			}
			c.mu.Lock()
			delete(c.runners, ct.RunnerName)
			c.touchLocked()
			c.mu.Unlock()
		}
		if busy == 0 {
			return nil
		}
		if first {
			c.warn(fmt.Sprintf("the labels changed: waiting for %d running job(s) before recreating the scale set; new jobs wait", busy))
		}
		c.setPhase("draining", "")
		if !sleep(ctx, drainEvery) {
			return ctx.Err()
		}
	}
}

// reapLoop removes runner containers that exited or never got a job, and their registrations.
func (c *Controller) reapLoop(ctx context.Context) {
	t := time.NewTicker(c.cfg.ReapEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.updateDisk()
		if err := c.reap(ctx); err != nil && ctx.Err() == nil {
			c.log.Error("reap", "error", err)
		}
	}
}

const idleRunnerTimeout = 15 * time.Minute

func (c *Controller) reap(ctx context.Context) error {
	list, err := c.docker.List(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, ct := range list {
		seen[ct.RunnerName] = true
		c.mu.Lock()
		r, known := c.runners[ct.RunnerName]
		hasJob, started, finishing := false, time.Time{}, time.Time{}
		if known {
			hasJob, started, finishing = r.Job != nil, r.Started, r.Finishing
		}
		want := 0
		if c.lastStats != nil {
			want = min(c.maxRunnersLocked(), c.lastStats.TotalAssignedJobs)
		}
		surplus := c.activeRunnersLocked() > want
		c.mu.Unlock()
		var reason string
		idle := false
		switch {
		case !known:
			reason = "not tracked by this controller"
		case !finishing.IsZero() && time.Since(finishing) < retireStale:
			continue // being retired after its job
		case !finishing.IsZero():
			reason = "still present after its job"
		case ct.State == "exited" || ct.State == "dead":
			reason = "container " + ct.State
		case !hasJob && surplus && time.Since(started) > idleRunnerTimeout && !c.docker.RunnerBusy(ctx, ct.ID):
			reason, idle = "idle without a job", true
		default:
			continue
		}
		// Unregister an idle runner before removing it: GitHub refuses while it has a job, so one
		// that was assigned a job just now is left alone.
		if idle && !c.removeRegistration(ctx, ct.RunnerName) {
			continue
		}
		c.log.Info("removing runner", "runner", ct.RunnerName, "reason", reason)
		c.event(Event{Level: "warn", Runner: ct.RunnerName, Text: "removing runner " + ct.RunnerName + ": " + reason})
		if err := c.docker.Remove(ctx, ct.ID); err != nil {
			c.log.Error("remove runner container", "runner", ct.RunnerName, "error", err)
			continue
		}
		// A runner that finished a job unregisters itself; anything else may still be registered.
		if !hasJob && !idle {
			c.removeRegistration(ctx, ct.RunnerName)
		}
		c.mu.Lock()
		delete(c.runners, ct.RunnerName)
		c.slotFreed = time.Now()
		c.touchLocked()
		c.mu.Unlock()
	}
	// Tracked runners whose container disappeared (removed by hand, Docker restart, ...).
	c.mu.Lock()
	now := time.Now()
	var gone []string
	for name, r := range c.runners {
		if !seen[name] && containerGone(r, now) {
			c.log.Warn("runner container is gone", "runner", name)
			delete(c.runners, name)
			c.slotFreed = now
			gone = append(gone, name)
		}
	}
	if len(gone) > 0 {
		c.touchLocked()
	}
	c.mu.Unlock()
	for _, name := range gone {
		c.event(Event{Level: "warn", Runner: name, Text: "runner " + name + "'s container disappeared; no longer tracked"})
	}
	return nil
}

// containerGone reports whether a tracked runner whose container is missing from the container list
// disappeared unexpectedly. A new runner's container may not exist yet, and a finished runner's
// container is being removed by retire (Docker stops listing it before the removal returns), so
// both get time before the runner counts as gone.
func containerGone(r *Runner, now time.Time) bool {
	if now.Sub(r.Started) <= time.Minute {
		return false
	}
	return r.Finishing.IsZero() || now.Sub(r.Finishing) >= retireStale
}

// adoptRunners takes over the runners of an earlier controller run (a redeploy or restart must not
// kill running jobs): running containers are tracked again and finish their job normally; stopped
// ones are removed together with their registration.
func (c *Controller) adoptRunners(ctx context.Context) error {
	list, err := c.docker.List(ctx)
	if err != nil {
		return fmt.Errorf("list runner containers: %w", err)
	}
	for _, ct := range list {
		if ct.State == "running" {
			busy := c.docker.RunnerBusy(ctx, ct.ID)
			c.mu.Lock()
			c.runners[ct.RunnerName] = &Runner{Name: ct.RunnerName, ContainerID: ct.ID, Started: ct.Created, Adopted: true, AdoptedBusy: busy}
			c.touchLocked()
			c.mu.Unlock()
			c.log.Info("adopted runner from an earlier run", "runner", ct.RunnerName, "busy", busy)
			state := "waiting for a job"
			if busy {
				state = "running a job"
			}
			c.event(Event{Runner: ct.RunnerName, Text: "took over runner " + ct.RunnerName + " from before the restart (" + state + ")"})
			continue
		}
		c.log.Info("removing stopped runner from an earlier run", "runner", ct.RunnerName, "state", ct.State)
		if err := c.docker.Remove(ctx, ct.ID); err != nil {
			return fmt.Errorf("remove runner container %s: %w", ct.RunnerName, err)
		}
		c.removeRegistration(ctx, ct.RunnerName)
	}
	return nil
}

// removeRegistration unregisters a runner from GitHub; it reports whether it is unregistered now.
func (c *Controller) removeRegistration(ctx context.Context, name string) bool {
	if name == "" {
		return true
	}
	ref, err := c.gh.GetRunnerByName(ctx, name)
	if err != nil {
		c.log.Warn("look up runner registration", "runner", name, "error", err)
		return false
	}
	if ref == nil {
		return true
	}
	if err := c.gh.RemoveRunner(ctx, int64(ref.ID)); err != nil {
		c.log.Warn("remove runner registration", "runner", name, "error", err)
		return false
	}
	c.log.Info("removed runner registration", "runner", name)
	return true
}

// Snapshot returns a copy of the current state for the status page.
func (c *Controller) Snapshot() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.status
	s.Runners = make([]Runner, 0, len(c.runners))
	for _, r := range c.runners {
		cp := *r
		if r.Job != nil {
			j := *r.Job
			cp.Job = &j
		}
		s.Runners = append(s.Runners, cp)
	}
	slices.SortFunc(s.Runners, func(a, b Runner) int { return a.Started.Compare(b.Started) })
	s.Jobs = slices.Clone(c.jobs)
	s.Events = slices.Clone(c.events)
	s.Safeguards = c.safe
	s.ImageMissing = c.imageMissingLocked()
	s.Update = c.update
	s.Safeguards.Queued = slices.Clone(c.safe.Queued)
	return s
}

func (c *Controller) setPhase(phase, problem string) {
	c.mu.Lock()
	c.status.Phase, c.status.Problem = phase, problem
	c.touchLocked()
	c.mu.Unlock()
}

func sameLabels(have, want []scaleset.Label) bool {
	norm := func(ls []scaleset.Label) []string {
		out := make([]string, 0, len(ls))
		for _, l := range ls {
			out = append(out, strings.ToLower(l.Name))
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(norm(have), norm(want))
}

func labelNames(ls []scaleset.Label) []string {
	out := make([]string, 0, len(ls))
	for _, l := range ls {
		out = append(out, l.Name)
	}
	return out
}

// workflowName turns "owner/repo/.github/workflows/ci.yml@refs/heads/main" into "ci.yml".
func workflowName(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// between formats the time from a to b ("unknown" if either is unset).
func between(a, b time.Time) string {
	if a.IsZero() || b.IsZero() {
		return "unknown"
	}
	return max(b.Sub(a), 0).Round(time.Second).String()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
