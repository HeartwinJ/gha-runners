# gha-runners

Self-hosted, ephemeral GitHub Actions runners for a single Linux host that also runs other things.

Each job gets a fresh runner container with its own Docker engine inside, so workflows that use
`docker build`, `docker compose`, service containers or Testcontainers work as they do on
GitHub-hosted runners. The container is removed after the job. The containers are isolated with
[Sysbox](https://github.com/nestybox/sysbox) instead of `--privileged`: root inside a runner is an
unprivileged user on the host. A systemd slice caps all runners together and gives them lower CPU
and IO priority than the host's other services.

> **Status: early.** What exists today is host setup, the runner image and an end-to-end self-test.
> The controller that registers runners with GitHub and starts one per queued job is not written yet.
> Only arm64 hosts (for example Ampere / Graviton / Oracle Cloud A1) are supported so far.

## How it works

- **Runner image** (`runner/`): the official `ghcr.io/actions/actions-runner` image plus Docker Engine,
  Docker Compose, build tools, ffmpeg, a QEMU x86_64 emulator and x86_64 runtime libraries. The entrypoint starts the inner
  Docker engine and runs exactly one job from a just-in-time (JIT) runner configuration.
- **Isolation:** runner containers use the `sysbox-runc` runtime: user namespaces (container root maps
  to an unprivileged host uid), a private `/proc` and `/sys`, and Docker-in-Docker without
  `--privileged`.
- **Resource limits:** each runner has its own CPU/memory/process limits, and all runners sit in
  `gha-runners.slice`, a systemd slice with a combined ceiling and low CPU/IO weight.
- **x64 on arm64:** QEMU user-mode emulation (Docker's static QEMU 10 build). Sysbox gives every container its own `binfmt_misc`,
  so the host's QEMU registration isn't visible inside; the entrypoint registers the emulator in each
  runner. Inside a runner, x86_64 programs, `docker run --platform linux/amd64 …` and
  `docker buildx build --platform linux/amd64 …` work, at emulation speed.
- **Disk:** the runner's inner `/var/lib/docker` is an anonymous Docker volume, deleted together with
  the container (`docker rm -v`).

## Requirements

- arm64 (aarch64) host, Ubuntu 24.04, kernel 6.8 or newer, cgroup v2
- Docker Engine from Docker's apt repository (not the snap), cgroup driver `systemd`
- Root access to run the setup

Other containers can keep running during setup. See the notes at the top of `host/setup.sh` for
exactly what it changes.

## Quick start

```bash
git clone https://github.com/HeartwinJ/gha-runners && cd gha-runners

# optional: settings (see below)
sudo mkdir -p /etc/gha-runners
sudo cp gha-runners.env.example /etc/gha-runners/gha-runners.env

sudo bash host/setup.sh        # QEMU binfmt, Sysbox, gha-runners.slice, smoke tests
sudo bash test/isolation.sh    # build the runner image, run its self-test under Sysbox
```

`test/isolation.sh` needs no GitHub access. It starts one runner with the configured limits and checks
inside it: Docker Engine, Compose (`up --wait`, healthchecks, host networking), published ports, inner
container limits, `docker build`, buildx with the `docker-container` driver, and x64 containers and
builds, and an x64 program run directly in the runner. It then removes the runner and checks that
nothing was left behind. Every script writes a `.log` file to the current directory.

### Running real jobs (manual, until the controller exists)

```bash
# where the GitHub CLI is logged in as a repository admin: one single-use runner registration per line
test/jit-configs.sh <owner/repo> 10 my-label > jit.txt

# on the host: run them, at most GHA_RUNNERS_MAX_RUNNERS at a time; each takes one job and is removed
sudo bash test/run-jit.sh jit.txt
```

Workflows target these runners with `runs-on: [self-hosted, my-label]`. `test/run-jit.sh` prints a
summary per runner (job, exit code, duration, peak memory and processes). Remove leftover registrations
with `test/jit-configs.sh <owner/repo> --cleanup`.

## Configuration

All settings are environment variables prefixed `GHA_RUNNERS_`, read in this order:

1. the environment of the script
2. the env file `/etc/gha-runners/gha-runners.env` (path overridable with `GHA_RUNNERS_ENV_FILE`)
3. built-in defaults

`sudo` drops your shell's environment, so on a server use the env file.
[`gha-runners.env.example`](gha-runners.env.example) lists every setting with its default:

| Setting | Default | Used for |
|---|---|---|
| `GHA_RUNNERS_SLICE_CPU_QUOTA` | `300%` | Combined CPU ceiling for all runners (100% = one core) |
| `GHA_RUNNERS_SLICE_MEMORY_MAX` | `14G` | Combined memory ceiling for all runners |
| `GHA_RUNNERS_SLICE_CPU_WEIGHT` / `_IO_WEIGHT` | `20` / `10` | Priority against other services (systemd default 100) |
| `GHA_RUNNERS_DOCKER_ADDRESS_POOL` | `10.200.0.0/16` | Docker address pool, only written if `daemon.json` has none |
| `GHA_RUNNERS_IMAGE` | `localhost/gha-runner:dev` | Runner image tag |
| `GHA_RUNNERS_RUNNER_VERSION` | `2.338.2` | actions/runner version (base image tag) |
| `GHA_RUNNERS_RUNNER_CPUS` / `_MEMORY` / `_PIDS` / `_SHM` | `2` / `7g` / `8192` / `2g` | Per-runner limits |
| `GHA_RUNNERS_RUNNER_CPU_SHARES` | `256` | Per-runner CPU weight |
| `GHA_RUNNERS_MIRROR_DOCKER` / `_MIRROR_GHCR` | empty | `host:port` of pull-through registry mirrors |
| `GHA_RUNNERS_CACHE_URL` | empty | Self-hosted Actions cache server base URL |
| `GHA_RUNNERS_MAX_RUNNERS` | `2` | Runners at once (`test/run-jit.sh`) |
| `GHA_RUNNERS_IDLE_TIMEOUT` | `1800` | Seconds a runner may wait for a job before removal (`test/run-jit.sh`) |

## Known limitations

- `nproc` inside a runner reports all host cores, not its CPU limit. Tools that size worker pools
  from it start more workers than they get CPU time for.
- x64 under QEMU is several times slower than native, and some programs don't run under user-mode
  emulation at all. Prefer arm64 builds or cross-compilation where you can.
- If runners reach services on the host (registry mirrors, cache server) over a Docker network,
  give that network a subnet outside 172.16.0.0/12 and 192.168.0.0/16. Otherwise it can collide with
  the networks Docker creates inside a runner.

## Security notes

Sysbox stops a job from becoming root on the host, but every runner still runs untrusted code from
your workflows on your server. Only connect these runners to repositories you trust, and never to
public repositories that accept pull requests from forks.

## License

[MIT](LICENSE)
