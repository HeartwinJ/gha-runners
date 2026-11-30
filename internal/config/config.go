// Package config reads the controller's settings from GHA_RUNNERS_* environment variables.
// Every secret also accepts a <NAME>_FILE variant (Docker secrets, mounted key files).
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	units "github.com/docker/go-units"
)

// Config is the complete controller configuration.
type Config struct {
	// GitHub
	GitHubURL         string // https://github.com/<org> (or <org>/<repo>)
	AppClientID       string // GitHub App client ID (the numeric App ID also works)
	AppInstallationID int64
	AppPrivateKey     string // PEM

	// Scale set
	ScaleSetName string
	Labels       []string
	RunnerGroup  string
	MaxRunners   int

	// Runner containers
	Image        string
	Runtime      string
	CgroupParent string
	Network      string
	CPUs         float64
	Memory       int64
	Pids         int64
	Shm          int64
	CPUShares    int64
	SelfTest     bool
	RunnerEnv    []string // passed to every runner (mirrors, cache server)

	// Safeguards
	MinFreeDisk  int64         // don't start runners below this much free disk
	DiskPath     string        // a path on the filesystem holding Docker's data
	StuckAfter   time.Duration // a matching job queued this long is reported
	CheckEvery   time.Duration // how often to look for stuck jobs
	AlertWebhook string        // optional: POST alerts here (Slack/Discord-style JSON)

	// Runner image updates
	AutoUpdate   bool          // rebuild the runner image when actions/runner releases a new version
	UpdateEvery  time.Duration // how often to check for a new release
	RebuildEvery time.Duration // rebuild even without a new release once the image is this old
	StateDir     string        // controller state (active image, build contexts); a Docker volume
	StateVolume  string        // that volume's name, mounted into the image builder container
	BuilderImage string        // Docker CLI image used to build runner images

	// Controller
	Listen     string
	UIPassword string
	LogLevel   string
	ReapEvery  time.Duration
}

const prefix = "GHA_RUNNERS_"

// DefaultEnvFile is read for settings not set in the environment (override: GHA_RUNNERS_ENV_FILE).
const DefaultEnvFile = "/etc/gha-runners/gha-runners.env"

// Load reads and validates the configuration. Precedence: non-empty environment variable, then the
// env file, then the default (the same rules as the host scripts' lib/env.sh).
func Load() (*Config, error) {
	var errs []error
	envFile := os.Getenv(prefix + "ENV_FILE")
	if envFile == "" {
		envFile = DefaultEnvFile
	}
	file, err := readEnvFile(envFile)
	if err != nil {
		errs = append(errs, err)
	}
	get := func(name, def string) string {
		if v, ok := os.LookupEnv(prefix + name); ok && v != "" {
			return v
		}
		if v := file[prefix+name]; v != "" {
			return v
		}
		return def
	}
	secret := func(name string) string {
		if v := get(name, ""); v != "" {
			return v
		}
		if f := get(name+"_FILE", ""); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s%s_FILE: %w", prefix, name, err))
				return ""
			}
			return strings.TrimSpace(string(b))
		}
		return ""
	}
	integer := func(name string, def int64) int64 {
		v := get(name, "")
		if v == "" {
			return def
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s%s: %q is not a whole number", prefix, name, v))
		}
		return n
	}
	bytes := func(name, def string) int64 {
		v := get(name, def)
		n, err := units.RAMInBytes(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s%s: %q is not a size like 7g or 512m", prefix, name, v))
		}
		return n
	}

	c := &Config{
		GitHubURL:     strings.TrimRight(get("GITHUB_URL", ""), "/"),
		AppClientID:   get("GITHUB_APP_CLIENT_ID", get("GITHUB_APP_ID", "")),
		AppPrivateKey: privateKey(secret("GITHUB_APP_PRIVATE_KEY")),
		ScaleSetName:  get("SCALE_SET_NAME", "gha-runners"),
		Labels:        splitList(get("LABELS", defaultLabels())),
		RunnerGroup:   get("RUNNER_GROUP", "default"),
		MaxRunners:    int(integer("MAX_RUNNERS", 2)),
		Image:         get("IMAGE", "localhost/gha-runner:dev"),
		Runtime:       get("RUNTIME", "sysbox-runc"),
		CgroupParent:  get("CGROUP_PARENT", "gha-runners.slice"),
		Network:       get("NETWORK", "gha-runners"),
		Memory:        bytes("RUNNER_MEMORY", "7g"),
		Pids:          integer("RUNNER_PIDS", 8192),
		Shm:           bytes("RUNNER_SHM", "2g"),
		CPUShares:     integer("RUNNER_CPU_SHARES", 256),
		SelfTest:      get("SELFTEST", "true") != "false",
		Listen:        get("LISTEN", ":8080"),
		UIPassword:    secret("UI_PASSWORD"),
		LogLevel:      get("LOG_LEVEL", "info"),
		ReapEvery:     30 * time.Second,
		MinFreeDisk:   bytes("MIN_FREE_DISK", "15g"),
		DiskPath:      get("DISK_PATH", "/etc/gha-runners"),
		AlertWebhook:  secret("ALERT_WEBHOOK_URL"),
		CheckEvery:    5 * time.Minute,
		AutoUpdate:    get("AUTO_UPDATE", "true") != "false",
		StateDir:      get("STATE_DIR", "/var/lib/gha-runners"),
		StateVolume:   get("STATE_VOLUME", "gha-runners-state"),
		BuilderImage:  get("BUILDER_IMAGE", "docker.io/library/docker:29-cli@sha256:4e60c31615e83523afbb59773b25d055c0da9edcd5f80a4c6a6eebad49de1a25"),
	}
	every, err := time.ParseDuration(get("UPDATE_EVERY", "6h"))
	if err != nil || every < time.Minute {
		errs = append(errs, fmt.Errorf("%sUPDATE_EVERY: must be a duration of at least 1m, like 6h", prefix))
	}
	c.UpdateEvery = every
	rebuild, err := time.ParseDuration(get("REBUILD_EVERY", "168h"))
	if err != nil || rebuild < time.Hour {
		errs = append(errs, fmt.Errorf("%sREBUILD_EVERY: must be a duration of at least 1h, like 168h", prefix))
	}
	c.RebuildEvery = rebuild
	stuck, err := time.ParseDuration(get("STUCK_AFTER", "10m"))
	if err != nil || stuck <= 0 {
		errs = append(errs, fmt.Errorf("%sSTUCK_AFTER: must be a duration like 10m", prefix))
	}
	c.StuckAfter = stuck
	c.AppInstallationID = integer("GITHUB_APP_INSTALLATION_ID", 0)
	cpus, err := strconv.ParseFloat(get("RUNNER_CPUS", "2"), 64)
	if err != nil || cpus <= 0 {
		errs = append(errs, fmt.Errorf("%sRUNNER_CPUS: must be a positive number", prefix))
	}
	c.CPUs = cpus
	for _, name := range []string{"MIRROR_DOCKER", "MIRROR_GHCR", "CACHE_URL"} {
		if v := get(name, ""); v != "" {
			c.RunnerEnv = append(c.RunnerEnv, prefix+name+"="+v)
		}
	}

	if u, err := url.Parse(c.GitHubURL); c.GitHubURL == "" || err != nil || u.Scheme != "https" || u.Host == "" {
		errs = append(errs, fmt.Errorf("%sGITHUB_URL is required, e.g. https://github.com/my-org", prefix))
	}
	if c.AppClientID == "" {
		errs = append(errs, fmt.Errorf("%sGITHUB_APP_CLIENT_ID (or %sGITHUB_APP_ID) is required", prefix, prefix))
	}
	if c.AppInstallationID <= 0 {
		errs = append(errs, fmt.Errorf("%sGITHUB_APP_INSTALLATION_ID is required", prefix))
	}
	if !strings.Contains(c.AppPrivateKey, "PRIVATE KEY") {
		errs = append(errs, fmt.Errorf("%sGITHUB_APP_PRIVATE_KEY or %sGITHUB_APP_PRIVATE_KEY_FILE must hold the App's PEM private key (or put it in %s)", prefix, prefix, DefaultPrivateKeyFile))
	}
	if len(c.UIPassword) < 12 {
		errs = append(errs, fmt.Errorf("%sUI_PASSWORD (or _FILE) is required and must be at least 12 characters", prefix))
	}
	if c.MaxRunners < 1 {
		errs = append(errs, fmt.Errorf("%sMAX_RUNNERS must be at least 1", prefix))
	}
	if len(c.Labels) == 0 {
		errs = append(errs, fmt.Errorf("%sLABELS must list at least one label", prefix))
	}
	return c, errors.Join(errs...)
}

// DefaultPrivateKeyFile is read when no private key is configured explicitly.
const DefaultPrivateKeyFile = "/etc/gha-runners/github-app.pem"

// privateKey accepts a PEM with real newlines or with literal \n escapes (single-line env values),
// and falls back to DefaultPrivateKeyFile.
func privateKey(v string) string {
	if v == "" {
		if b, err := os.ReadFile(DefaultPrivateKeyFile); err == nil {
			v = string(b)
		}
	}
	return strings.TrimSpace(strings.ReplaceAll(v, `\n`, "\n"))
}

// readEnvFile parses KEY=value lines (Compose env_file format) and keeps GHA_RUNNERS_* keys.
// A missing file is not an error.
func readEnvFile(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok || !strings.HasPrefix(k, prefix) || strings.ContainsAny(k, " \t#") {
			continue
		}
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out, nil
}

// defaultLabels matches GitHub's own label for the host's architecture.
func defaultLabels() string {
	if runtime.GOARCH == "amd64" {
		return "self-hosted,Linux,X64"
	}
	return "self-hosted,Linux,ARM64"
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
