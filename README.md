# gha-runners

Self-hosted, ephemeral GitHub Actions runners for a single Linux host that also runs other things.

Each job gets a fresh runner container with its own Docker engine inside, so workflows that use
`docker build`, `docker compose`, service containers or Testcontainers work as they do on
GitHub-hosted runners. The container is removed after the job. The containers are isolated with
[Sysbox](https://github.com/nestybox/sysbox) instead of `--privileged`: root inside a runner is an
unprivileged user on the host. A systemd slice caps all runners together and gives them lower CPU
and IO priority than the host's other services.

> **Status: early.** The controller, runner image and stack are new; expect rough edges. Runs on
> arm64 hosts (Ampere / Graviton / Oracle Cloud A1), where it is used in production, and x86_64
> hosts, which are newer and less tested.

## How it works

- **Controller** (`cmd/`, `internal/`): registers a
  [runner scale set](https://docs.github.com/en/actions/concepts/runners/runner-scale-sets) with GitHub
  using [`actions/scaleset`](https://github.com/actions/scaleset), and starts one single-use runner
  container per assigned job, up to a maximum. GitHub delivers jobs over a long poll: no webhook and
  no inbound port. Finished runners are removed with their storage; leftovers from crashes or
  restarts are cleaned up automatically. Before taking jobs it runs the runner image's self-test and
  starts no runners until it passes (it retries by itself).
- **Runner image** (`runner/`): the official `ghcr.io/actions/actions-runner` image plus Docker Engine,
  Docker Compose, build tools, `gh`, `jq`, `yq`, `git-lfs`, ffmpeg and, on arm64, a QEMU x86_64
  emulator and x86_64 runtime libraries. It sets the same environment as GitHub's `ubuntu-24.04`
  images (`ImageOS`, `RUNNER_TOOL_CACHE`, …), and its tool cache is pre-filled with Node 24, Go 1.26,
  Python 3.13 and Temurin 21, so `setup-node`, `setup-go`, `setup-python` and `setup-java` don't download them.
- **Isolation:** runner containers use the `sysbox-runc` runtime: user namespaces (container root maps
  to an unprivileged host uid), a private `/proc` and `/sys`, and Docker-in-Docker without
  `--privileged`.
- **Resource limits:** each runner has its own CPU/memory/process limits, and all runners sit in
  `gha-runners.slice`, a systemd slice with a combined ceiling and low CPU/IO weight.
- **Caches:** the stack includes an Actions cache server
  ([falcondev-oss/github-actions-cache-server](https://github.com/falcondev-oss/github-actions-cache-server))
  for `actions/cache` and `setup-*` caches (artifacts still go to GitHub), and pull-through registry
  mirrors for Docker Hub and ghcr.io, so each job's fresh Docker engine pulls images from local disk
  after the first time.
- **x64 on arm64 hosts:** QEMU user-mode emulation (Docker's static QEMU 10 build). Sysbox gives every
  container its own `binfmt_misc`, so the entrypoint registers the emulator in each runner. Inside a
  runner, x86_64 programs, `docker run --platform linux/amd64 …` and
  `docker buildx build --platform linux/amd64 …` work, at emulation speed.
- **Updates:** when `actions/runner` publishes a new release, the controller rebuilds the runner
  image on the host, runs its self-test, and switches new runners to it only if the test passes.
  (GitHub stops assigning jobs to self-hosted runners that fall too far behind.) It also rebuilds
  weekly for Ubuntu package updates; trigger one by hand with
  `curl -u x:$PASSWORD -X POST -H 'X-GHA-Runners: 1' http://127.0.0.1:8480/api/rebuild`.
- **Safeguards:** restarting or redeploying the controller doesn't touch running jobs (it adopts
  their runners on start). A stopped container (`<scale set>-keep-image-…`) holds the current runner
  image so that `docker image prune -a` leaves it alone; if the image disappears anyway, the
  controller alerts, falls back to the configured image after a self-test, and rebuilds. No new runners start while free disk is below a minimum. Jobs for these
  labels that wait too long are reported, so capacity problems and label mistakes don't go unnoticed.
- **Web UI:** sign in with the instance password for one live page: overall health with every reason
  it isn't plainly healthy, runners and waiting jobs with running times, job history with links to
  GitHub, 24-hour pickup/run times and success rate, free disk, the runner image (version, self-test,
  rebuild progress) and an activity log of what the controller did and why. The controller pushes
  each change as it happens (Server-Sent Events) and the whole page is drawn from that one state, so
  its parts always agree; every figure that comes from a periodic check shows how old it is. Pause or
  resume taking jobs, change the runner limit, rebuild the image, follow a runner's output live and
  browse the image's software list. Light and dark themes. Job history (last 1000), the activity log
  and settings survive restarts. Optionally published through a Cloudflare Tunnel. Alerts also go to
  the activity log, the controller log and, optionally, a Slack/Discord-style webhook.

## Requirements

- arm64 (aarch64) or x86_64 host, Ubuntu 24.04, kernel 6.8 or newer, cgroup v2
- Docker Engine from Docker's apt repository (not the snap), cgroup driver `systemd`, Compose v2
- A GitHub organization where you can create a GitHub App

Other containers can keep running during setup. See the notes at the top of `host/setup.sh` for
exactly what it changes.

## Setup

### 1. Prepare the host (once)

```bash
git clone https://github.com/HeartwinJ/gha-runners && cd gha-runners
sudo bash host/setup.sh        # QEMU binfmt, Sysbox, gha-runners.slice, smoke tests
sudo bash test/isolation.sh    # optional: build the runner image and self-test it under Sysbox
```

### 2. Create a GitHub App

1. In your organization: **Settings → Developer settings → GitHub Apps → New GitHub App**.
2. Any unique name; the homepage URL can be this repository. Leave the callback URL empty and every
   user-authorization option off. **Untick Webhook → Active.**
3. Permissions:
   - Organization → **Self-hosted runners: Read and write**
   - Repository → **Actions: Read-only**, **Metadata: Read-only**
4. **Only on this account**, then create it. Note the **Client ID**, then **Generate a private key**
   (a `.pem` file downloads).
5. **Install App** → your organization → All repositories (or the ones that use these runners).
   The number at the end of the installation page's URL is the **installation ID**.
6. **Settings → Actions → Runner groups → Default**: make sure public repositories are **not** allowed.

### 3. Configure and start the stack

```bash
sudo mkdir -p /etc/gha-runners && sudo chmod 700 /etc/gha-runners
sudo install -m 600 ~/your-app.private-key.pem /etc/gha-runners/github-app.pem
sudo install -m 600 /dev/null /etc/gha-runners/gha-runners.env
sudoedit /etc/gha-runners/gha-runners.env
```

```bash
GHA_RUNNERS_GITHUB_URL=https://github.com/my-org
GHA_RUNNERS_GITHUB_APP_CLIENT_ID=Iv23...
GHA_RUNNERS_GITHUB_APP_INSTALLATION_ID=12345678
GHA_RUNNERS_UI_PASSWORD=...   # at least 12 characters, e.g. openssl rand -base64 24
```

```bash
docker compose up -d --build
docker compose logs -f controller
```

The first start builds both images and runs the runner self-test (a few minutes). The web UI is at
`http://127.0.0.1:8480` on the host; sign in with your password. Scripts can use the JSON API with
HTTP basic auth (any user name, the password): `GET /api/status`, `POST /api/rebuild`. Then target the runners from
a workflow:

```yaml
jobs:
  build:
    runs-on: [self-hosted, Linux, ARM64]   # X64 on an x86_64 host (default labels follow the host)
```

To reach the status page from elsewhere, create a Cloudflare Tunnel, route a hostname to
`http://controller:8080`, protect it with a Cloudflare Access policy, set
`GHA_RUNNERS_CLOUDFLARE_TUNNEL_TOKEN` in a `.env` file next to `compose.yml` (Compose doesn't read
`/etc/gha-runners/gha-runners.env`) and start with `COMPOSE_PROFILES=tunnel`.

Using a deployment tool (Komodo, Portainer, …)? Point it at `compose.yml` and put the settings in
the stack's environment instead of the env file; values set there take precedence.

## Configuration

All settings are environment variables prefixed `GHA_RUNNERS_`. The controller reads, in order: the
container's environment (from the stack's `.env` or your deployment tool), then
`/etc/gha-runners/gha-runners.env`, then built-in defaults. The host scripts read the same env file.
[`gha-runners.env.example`](gha-runners.env.example) lists every setting with its default. Settings
marked `[compose]` there are used by Compose itself, so they work only from `.env` or the environment.

## Testing tools

- `test/isolation.sh`: builds the runner image and runs its self-test under Sysbox with the real
  limits (no GitHub needed), then checks nothing was left behind.
- `test/jit-configs.sh` + `test/run-jit.sh`: run single-use runners from just-in-time configs made
  with the GitHub CLI, without the controller. Useful to test the image against real workflows.

## Changing the web UI

The UI is one page, `internal/web/static/app.js`: Preact with htm (tagged templates, so no JSX and
no bundler), drawn from the state stream at `/events`. The server derives everything the page shows
in `internal/web/view.go`; the stream is in `internal/web/live.go`. The login page and the page shell
are Go templates (`internal/web/templates.go`). Styling is Tailwind CSS with daisyUI, icons are
Lucide. The built CSS, Preact, font and icon set are committed in `internal/web/static` and
`internal/web/icons_gen.go`, so building the controller needs only Go. After changing `app.js`, the
templates, `internal/web/ui/app.css` or the icon list in `internal/web/ui/build.mjs`, rebuild them
with Node: `cd internal/web/ui && npm ci && npm run build` (CI checks they are current).

## Known limitations

- `nproc` inside a runner reports all host cores, not its CPU limit. Tools that size worker pools
  from it start more workers than they get CPU time for.
- On arm64 hosts, x64 under QEMU is several times slower than native, and some programs don't run under user-mode
  emulation at all. Prefer arm64 builds or cross-compilation where you can.
- A scale set's labels can't be changed in place; changing `GHA_RUNNERS_LABELS` recreates the scale
  set on the next controller start, after the jobs still running have finished.

## Security notes

- Sysbox stops a job from becoming root on the host, but every runner still runs untrusted code from
  your workflows on your server. Only connect these runners to repositories you trust, and never to
  public repositories that accept pull requests from forks.
- The controller and the tunnel are on their own Docker network, so jobs can't reach the web UI. Jobs
  do share a network with each other, the cache server and the registry mirrors: concurrent jobs can
  reach each other's ports, and any job can write cache entries that other repositories' jobs restore.
- The controller has the host's Docker socket mounted, which is equivalent to root on the host.
  Protect the status page (password, and Cloudflare Access if published) and the GitHub App key.

## License

[MIT](LICENSE)
