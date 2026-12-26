// Package runners creates, inspects and removes runner containers on the host's Docker engine.
package runners

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/HeartwinJ/gha-runners/internal/config"
)

// Container labels. Everything the controller creates carries LabelManaged, so cleanup can never
// touch containers it did not create.
const (
	LabelManaged  = "io.gha-runners.managed"
	LabelRole     = "io.gha-runners.role"
	LabelScaleSet = "io.gha-runners.scale-set"
	LabelRunner   = "io.gha-runners.runner-name"
	LabelKeeps    = "io.gha-runners.keeps-image" // image ID and tag a keeper container holds

	roleRunner   = "runner"
	roleSelfTest = "self-test"
	roleBuilder  = "builder"
	roleInspect  = "inspect"
	roleKeep     = "keep-image"
)

// Docker wraps the Docker API for runner containers.
type Docker struct {
	api *dockerclient.Client
	cfg *config.Config
}

// Container is a runner container as seen by the controller.
type Container struct {
	ID         string
	RunnerName string
	State      string // created, running, exited, ...
	Created    time.Time
}

// New connects to the Docker engine (DOCKER_HOST or the default socket).
func New(cfg *config.Config) (*Docker, error) {
	api, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &Docker{api: api, cfg: cfg}, nil
}

// Preflight checks what runner containers need: the image, the runtime and the network.
func (d *Docker) Preflight(ctx context.Context, image string) error {
	info, err := d.api.Info(ctx)
	if err != nil {
		return fmt.Errorf("docker engine not reachable: %w", err)
	}
	if _, ok := info.Runtimes[d.cfg.Runtime]; !ok {
		return fmt.Errorf("docker runtime %q not available on the host (install Sysbox: host/setup.sh)", d.cfg.Runtime)
	}
	if _, err := d.api.ImageInspect(ctx, image); err != nil {
		return fmt.Errorf("runner image %s not found (build it: docker compose build runner-image): %w", image, err)
	}
	if _, err := d.api.NetworkInspect(ctx, d.cfg.Network, network.InspectOptions{}); err != nil {
		return fmt.Errorf("network %q not found: %w", d.cfg.Network, err)
	}
	return nil
}

func (d *Docker) hostConfig() *container.HostConfig {
	return &container.HostConfig{
		Runtime:     d.cfg.Runtime,
		NetworkMode: container.NetworkMode(d.cfg.Network),
		ShmSize:     d.cfg.Shm,
		Resources: container.Resources{
			CgroupParent: d.cfg.CgroupParent,
			NanoCPUs:     int64(d.cfg.CPUs * 1e9),
			Memory:       d.cfg.Memory,
			MemorySwap:   d.cfg.Memory, // no swap
			PidsLimit:    &d.cfg.Pids,
			CPUShares:    d.cfg.CPUShares,
		},
	}
}

func (d *Docker) labels(role, runnerName string) map[string]string {
	l := map[string]string{LabelManaged: "true", LabelRole: role, LabelScaleSet: d.cfg.ScaleSetName}
	if runnerName != "" {
		l[LabelRunner] = runnerName
	}
	return l
}

// StartRunner starts one single-use runner container for the given JIT config.
func (d *Docker) StartRunner(ctx context.Context, image, runnerName, jitConfig string) (string, error) {
	env := append([]string{"ACTIONS_RUNNER_INPUT_JITCONFIG=" + jitConfig}, d.cfg.RunnerEnv...)
	created, err := d.api.ContainerCreate(ctx,
		&container.Config{Image: image, Env: env, Labels: d.labels(roleRunner, runnerName)},
		d.hostConfig(), nil, nil, runnerName)
	if err != nil {
		return "", fmt.Errorf("create runner container: %w", err)
	}
	if err := d.api.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		_ = d.Remove(context.WithoutCancel(ctx), created.ID)
		return "", fmt.Errorf("start runner container: %w", err)
	}
	return created.ID, nil
}

// RunnerBusy reports whether the runner in the container has started a job (from its log), for
// runners whose JobStarted message the controller did not see (e.g. adopted after a restart).
// On any error it answers true, so callers never remove a runner they can't check.
func (d *Docker) RunnerBusy(ctx context.Context, id string) bool {
	out, err := d.logs(ctx, id)
	if err != nil {
		return true
	}
	return strings.Contains(out, "Running job: ")
}

// WaitExit waits up to timeout for the container to stop on its own. It reports whether it did.
func (d *Docker) WaitExit(ctx context.Context, id string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	waitC, errC := d.api.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case <-waitC:
		return true
	case err := <-errC:
		return dockerclient.IsErrNotFound(err)
	}
}

// Remove deletes a container together with its anonymous volumes (the runner's inner /var/lib/docker).
func (d *Docker) Remove(ctx context.Context, id string) error {
	err := d.api.ContainerRemove(ctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true})
	if err == nil || dockerclient.IsErrNotFound(err) || strings.Contains(err.Error(), "already in progress") {
		return nil
	}
	return err
}

// List returns this scale set's runner containers (any state).
func (d *Docker) List(ctx context.Context) ([]Container, error) {
	f := filters.NewArgs(
		filters.Arg("label", LabelManaged+"=true"),
		filters.Arg("label", LabelRole+"="+roleRunner),
		filters.Arg("label", LabelScaleSet+"="+d.cfg.ScaleSetName),
	)
	list, err := d.api.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
	if err != nil {
		return nil, err
	}
	out := make([]Container, 0, len(list))
	for _, c := range list {
		out = append(out, Container{ID: c.ID, RunnerName: c.Labels[LabelRunner], State: c.State, Created: time.Unix(c.Created, 0)})
	}
	return out, nil
}

// SelfTestResult is the outcome of running the image's self-test.
type SelfTestResult struct {
	Failures int
	Duration time.Duration
	Output   string
}

var selfTestSummary = regexp.MustCompile(`(?m)^self-test: (\d+) failure`)

// SelfTest runs the runner image's built-in self-test with the real runner settings
// (runtime, limits, slice, network, mirrors, cache) and returns its result.
func (d *Docker) SelfTest(ctx context.Context, image string) (SelfTestResult, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	created, err := d.api.ContainerCreate(ctx,
		&container.Config{Image: image, Env: d.cfg.RunnerEnv, Cmd: []string{"self-test"}, Labels: d.labels(roleSelfTest, "")},
		d.hostConfig(), nil, nil, d.cfg.ScaleSetName+"-selftest-"+strconv.FormatInt(start.Unix(), 36))
	if err != nil {
		return SelfTestResult{}, fmt.Errorf("create self-test container: %w", err)
	}
	defer func() { _ = d.Remove(context.WithoutCancel(ctx), created.ID) }()
	if err := d.api.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return SelfTestResult{}, fmt.Errorf("start self-test container: %w", err)
	}
	waitC, errC := d.api.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	select {
	case <-waitC:
	case err := <-errC:
		return SelfTestResult{}, fmt.Errorf("self-test: %w", err)
	}
	out, err := d.logs(context.WithoutCancel(ctx), created.ID)
	if err != nil {
		return SelfTestResult{}, err
	}
	res := SelfTestResult{Duration: time.Since(start), Output: out, Failures: -1}
	if m := selfTestSummary.FindStringSubmatch(out); m != nil {
		res.Failures, _ = strconv.Atoi(m[1])
	}
	if res.Failures < 0 {
		return res, fmt.Errorf("self-test ended without a summary line; last output: %s", lastLines(out, 5))
	}
	return res, nil
}

// CleanupHelpers removes what an earlier controller run left behind when it stopped during a
// self-test or an image build: helper containers (never runners) and build context directories.
func (d *Docker) CleanupHelpers(ctx context.Context) error {
	for _, role := range []string{roleSelfTest, roleBuilder, roleInspect} {
		f := filters.NewArgs(filters.Arg("label", LabelManaged+"=true"), filters.Arg("label", LabelRole+"="+role))
		list, err := d.api.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
		if err != nil {
			return err
		}
		for _, c := range list {
			if err := d.Remove(ctx, c.ID); err != nil {
				return err
			}
		}
	}
	dirs, _ := filepath.Glob(filepath.Join(d.cfg.StateDir, buildDirPrefix+"*"))
	for _, dir := range dirs {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}

func (d *Docker) logs(ctx context.Context, id string) (string, error) {
	rc, err := d.api.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return "", fmt.Errorf("container logs: %w", err)
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := stdcopy.StdCopy(&buf, &buf, io.LimitReader(rc, 1<<20)); err != nil {
		return "", fmt.Errorf("read container logs: %w", err)
	}
	return strings.TrimSpace(buf.String()), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
