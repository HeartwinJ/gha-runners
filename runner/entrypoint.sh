#!/bin/bash
# Runner container entrypoint.
#   1. register QEMU x86_64 in this container's own binfmt_misc (Sysbox namespaces it)
#   2. cgroup v2 leaf setup so the inner dockerd can create child cgroups
#   3. optional registry mirrors, then start the inner dockerd
#   4. `self-test` mode, or run exactly one job from ACTIONS_RUNNER_INPUT_JITCONFIG
#
# Runtime settings (all optional):
#   GHA_RUNNERS_MIRROR_DOCKER  host:port of a pull-through mirror for docker.io (plain HTTP)
#   GHA_RUNNERS_MIRROR_GHCR    host:port of a pull-through mirror for ghcr.io (plain HTTP)
#   GHA_RUNNERS_CACHE_URL      self-hosted Actions cache server base URL (ending in /)
#   SELFTEST_HOLD=<secs>       self-test only: sleep after the summary so the host can inspect the container
set -euo pipefail

# --- 1. x64 emulation: the standard qemu-x86_64 handler (magic/mask) with the static QEMU shipped in this
# image. P = preserve argv[0], O = pass an open fd, F = kernel opens the interpreter now, so it also works
# inside inner containers.
register_x64() {
  [ "$(uname -m)" = x86_64 ] && return 0   # x86_64 host: x64 runs natively, nothing to emulate
  local d=/proc/sys/fs/binfmt_misc qemu=/usr/libexec/gha-runners/qemu-x86_64
  [ -x "$qemu" ] || { echo "binfmt: $qemu missing, x64 disabled" >&2; return 0; }
  [ -e "$d/register" ] || sudo mount -t binfmt_misc binfmt_misc "$d" 2>/dev/null \
    || { echo "binfmt: cannot mount binfmt_misc, x64 disabled" >&2; return 0; }
  [ -e "$d/qemu-x86_64" ] && return 0
  printf '%s' ":qemu-x86_64:M::\x7f\x45\x4c\x46\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00:\xff\xff\xff\xff\xff\xfe\xfe\xfc\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff:$qemu:POF" \
    | sudo tee "$d/register" >/dev/null 2>&1 || echo "binfmt: registering qemu-x86_64 failed, x64 disabled" >&2
}
register_x64

# --- 2. cgroups: move everything into a leaf and enable all controllers for children (docker:dind trick).
sudo mkdir -p /sys/fs/cgroup/init
for p in $(cat /sys/fs/cgroup/cgroup.procs); do echo "$p" | sudo tee /sys/fs/cgroup/init/cgroup.procs >/dev/null 2>&1 || true; done
sed 's/\(\S\+\)/+\1/g' /sys/fs/cgroup/cgroup.controllers | sudo tee /sys/fs/cgroup/cgroup.subtree_control >/dev/null

# --- 3. registry mirrors (both fall back to the real registry if the mirror is down), then dockerd.
sudo mkdir -p /etc/docker
if [ -n "${GHA_RUNNERS_MIRROR_DOCKER:-}" ]; then
  printf '{\n  "registry-mirrors": ["http://%s"]\n}\n' "$GHA_RUNNERS_MIRROR_DOCKER" | sudo tee /etc/docker/daemon.json >/dev/null
fi
if [ -n "${GHA_RUNNERS_MIRROR_GHCR:-}" ]; then
  sudo mkdir -p /etc/docker/certs.d/ghcr.io
  printf 'server = "https://ghcr.io"\n\n[host."http://%s"]\n  capabilities = ["pull", "resolve"]\n' "$GHA_RUNNERS_MIRROR_GHCR" \
    | sudo tee /etc/docker/certs.d/ghcr.io/hosts.toml >/dev/null
fi
# shellcheck disable=SC2024  # the log is meant to be written by the runner user, not root
sudo dockerd --host "$DOCKER_HOST" --group docker >/tmp/dockerd.log 2>&1 &
for _ in $(seq 120); do docker version >/dev/null 2>&1 && break; sleep 0.5; done
docker version >/dev/null 2>&1 || { echo "dockerd did not start" >&2; tail -40 /tmp/dockerd.log >&2; exit 1; }

# Cache server: the runner overwrites ACTIONS_RESULTS_URL for every job, so rename the variable it
# writes (UTF-16 string in Runner.Worker.dll) and set the real one ourselves. Only when configured:
# without a cache server, jobs keep GitHub's service (cache and artifacts both depend on it).
if [ -n "${GHA_RUNNERS_CACHE_URL:-}" ]; then
  python3 -I -c "import sys; p='/home/runner/bin/Runner.Worker.dll'; b=open(p,'rb').read(); o='ACTIONS_RESULTS_URL'.encode('utf-16-le'); n='ACTIONS_RESULTS_ORL'.encode('utf-16-le'); c=b.count(o); c or b.count(n) or sys.exit('ACTIONS_RESULTS_URL not found in Runner.Worker.dll'); c and open(p,'wb').write(b.replace(o,n))"
  export ACTIONS_RESULTS_URL=$GHA_RUNNERS_CACHE_URL
fi

# --- 4a. self-test (no GitHub needed).
if [ "${1:-}" = "self-test" ]; then
  ok() { echo "  ok   $*"; }; bad() { echo "  FAIL $*"; fails=$((fails+1)); }; skip() { echo "  skip $*"; }; fails=0
  t0=$(date +%s)
  echo "self-test: $(nproc) CPUs, memory.max=$(cat /sys/fs/cgroup/memory.max), pids.max=$(cat /sys/fs/cgroup/pids.max), /dev/shm $(df -h /dev/shm | awk 'NR==2{print $2}'), uid=$(id -u), arch=$(uname -m)"
  echo "           cgroup ctrls: $(cat /sys/fs/cgroup/cgroup.subtree_control)"
  echo "           /var/lib/docker: $(findmnt -no SOURCE,FSTYPE /var/lib/docker 2>/dev/null || echo '(not a mount)')"
  ok "docker engine $(docker info --format '{{.ServerVersion}} storage={{.Driver}} cgroup={{.CgroupDriver}}/v{{.CgroupVersion}} runtime={{.DefaultRuntime}}')"
  sudo -n true 2>/dev/null && ok "passwordless sudo" || bad "passwordless sudo"
  docker compose version >/dev/null 2>&1 && ok "$(docker compose version)" || bad "docker compose plugin"
  ffmpeg -hide_banner -version 2>/dev/null | head -1 | grep -q 'version n7' && ok "ffmpeg 7.x" || bad "ffmpeg 7.x"
  [ "${ImageOS:-}" = ubuntu24 ] && [ -w "${RUNNER_TOOL_CACHE:-/nonexistent}" ] && ok "ImageOS=$ImageOS, tool cache $RUNNER_TOOL_CACHE writable" || bad "hosted-runner environment (ImageOS/RUNNER_TOOL_CACHE)"
  for t in node go Python Java_Temurin-Hotspot_jdk; do
    v=$(cd "${RUNNER_TOOL_CACHE:-/nonexistent}/$t" 2>/dev/null && for d in */; do { [ -e "$d"arm64.complete ] || [ -e "$d"aarch64.complete ] || [ -e "$d"x64.complete ]; } && printf '%s ' "${d%/}"; done)
    [ -n "$v" ] && ok "tool cache $t: $v" || bad "tool cache $t missing"
  done
  for t in gh yq jq git-lfs; do command -v "$t" >/dev/null && ok "$t: $("$t" --version 2>&1 | head -1)" || bad "$t missing"; done

  # published port reachable (retry PING: docker-proxy accepts before redis listens)
  if timeout 120 docker run --rm -d --name st-redis -p 6379 docker.io/library/redis:7-alpine >/dev/null 2>&1; then
    port=$(docker port st-redis 6379/tcp | head -1 | sed 's/.*://'); r=
    for _ in $(seq 30); do
      r=$( (exec 3<>/dev/tcp/127.0.0.1/"$port"; printf 'PING\r\n' >&3; timeout 5 head -c 7 <&3) 2>/dev/null || true)
      [[ $r == +PONG* ]] && break; sleep 0.5
    done
    [[ $r == +PONG* ]] && ok "published port answers (redis PONG)" || bad "published port"
    docker rm -f st-redis >/dev/null 2>&1
  else bad "docker run"; fi

  # compose: spaced exec-form healthcheck args, service_healthy, network_mode host
  d=$(mktemp -d); cat > "$d/compose.yml" <<'YML'
services:
  db:
    image: docker.io/library/redis:7-alpine
    healthcheck: { test: ["CMD", "sh", "-c", "redis-cli ping | grep -q PONG"], interval: 2s, retries: 15 }
  app:
    image: docker.io/library/alpine:3
    command: sleep 60
    depends_on: { db: { condition: service_healthy } }
  hostnet:
    image: docker.io/library/busybox:1.37.0-musl
    network_mode: host
    command: ["sh", "-c", "mkdir -p /w && echo ok > /w/index.html && exec httpd -f -p 127.0.0.1:28999 -h /w"]
    healthcheck: { test: ["CMD", "wget", "-qO-", "--header", "X-Test: a b", "http://127.0.0.1:28999/"], interval: 2s, retries: 15 }
YML
  if timeout 180 docker compose -f "$d/compose.yml" -p st up -d --wait --quiet-pull >/dev/null 2>&1; then
    ok "compose up --wait: healthchecks with spaced args, service_healthy dependency, network_mode host"
  else bad "compose up --wait ($(docker ps -a --format '{{.Names}}={{.Status}}' | tr '\n' ' '))"; fi
  docker compose -f "$d/compose.yml" -p st down -t 1 >/dev/null 2>&1 || true

  # inner container resource limits
  m=$(docker run --rm --memory 256m docker.io/library/alpine:3 cat /sys/fs/cgroup/memory.max 2>/dev/null || true)
  [ "$m" = 268435456 ] && ok "inner container memory limit enforced" || bad "inner container cgroups (memory.max=$m)"

  # docker build + localhost/ tag usable
  d=$(mktemp -d); printf 'FROM docker.io/library/alpine:3\nRUN echo ok > /f\n' > "$d/Dockerfile"
  if timeout 180 docker build -q -t localhost/st/plain:t "$d" >/dev/null 2>&1 && docker image inspect localhost/st/plain:t >/dev/null 2>&1
  then ok "docker build (image tagged localhost/... is usable)"; else bad "docker build"; fi

  # buildx docker-container driver (what docker/setup-buildx-action creates)
  if docker buildx create --name st --driver docker-container --use >/dev/null 2>&1 \
     && timeout 300 docker buildx build -q -t st-buildx --load "$d" >/dev/null 2>&1; then ok "buildx (docker-container driver) build --load"
  else bad "buildx docker-container build"; fi

  # x64 emulation inside the runner
  f=/proc/sys/fs/binfmt_misc/qemu-x86_64
  if [ "$(uname -m)" = x86_64 ] || [ -e "$f" ]; then
    if [ "$(uname -m)" = x86_64 ]; then skip "binfmt qemu-x86_64 (x86_64 host: native)"
    else ok "binfmt qemu-x86_64 registered in this container ($(grep -E '^(enabled|flags)' "$f" | tr '\n' ' '))"; fi
    a=$(timeout 180 docker run --rm --platform linux/amd64 docker.io/library/alpine:3 uname -m 2>&1 | tail -1 || true)
    [ "$a" = x86_64 ] && ok "linux/amd64 container in inner docker (uname -m = x86_64)" || bad "amd64 container ($a)"
    d2=$(mktemp -d); printf 'FROM docker.io/library/alpine:3\nRUN uname -m > /arch\n' > "$d2/Dockerfile"
    if timeout 600 docker buildx build -q --platform linux/amd64 -t st-x64 --load "$d2" >/dev/null 2>&1 \
       && [ "$(docker run --rm --platform linux/amd64 st-x64 cat /arch 2>/dev/null)" = x86_64 ]
    then ok "buildx --platform linux/amd64 build (RUN step emulated)"; else bad "emulated amd64 build"; fi
    a=$(timeout 300 docker run --rm --platform linux/amd64 docker.io/library/node:24-alpine node -e 'console.log(process.arch)' 2>&1 | tail -1 || true)
    [ "$a" = x64 ] && ok "Node 24 runs under x64 emulation (process.arch = x64)" || bad "Node 24 under x64 emulation ($a)"
    # x64 glibc program run directly in the runner (needs the image's amd64 multiarch libraries)
    d3=$(mktemp -d); c=$(docker create --platform linux/amd64 docker.io/library/busybox:1.37.0-glibc 2>/dev/null || true)
    [ -n "$c" ] && docker cp -q "$c:/bin/busybox" "$d3/busybox" 2>/dev/null; [ -n "$c" ] && docker rm "$c" >/dev/null 2>&1
    a=$("$d3/busybox" uname -m 2>&1 || true)
    [ "$a" = x86_64 ] && ok "x64 glibc binary runs directly in the runner (uname -m = x86_64)" || bad "x64 binary in runner ($a)"
  else bad "binfmt qemu-x86_64 not registered (x64 emulation unavailable)"; fi

  # mirrors / cache server, only when configured
  check_mirror() {   # <setting name> <host:port or empty> <image to pull> <repo expected in the mirror's catalog>
    local var=$1 host=$2 img=$3 repo=$4
    [ -n "$host" ] || { skip "mirror for ${img%%/*} ($var not configured)"; return; }
    if ! curl -fs -m 3 -o /dev/null "http://$host/v2/"; then bad "mirror $host ($var) not reachable"; return; fi
    # The catalog comes in pages of 100: start just before the repository instead of at the first one.
    if timeout 120 docker pull -q "$img" >/dev/null 2>&1 && curl -fs -m 3 "http://$host/v2/_catalog?n=100&last=${repo%?}" | grep "\"$repo\"" >/dev/null
    then ok "pull $img served by mirror $host"; else bad "pull $img via mirror $host"; fi
  }
  check_mirror GHA_RUNNERS_MIRROR_DOCKER "${GHA_RUNNERS_MIRROR_DOCKER:-}" docker.io/library/hello-world:latest library/hello-world
  check_mirror GHA_RUNNERS_MIRROR_GHCR "${GHA_RUNNERS_MIRROR_GHCR:-}" ghcr.io/linuxcontainers/alpine:latest linuxcontainers/alpine
  if [ -n "${GHA_RUNNERS_CACHE_URL:-}" ]; then
    curl -fsS -m 5 "${GHA_RUNNERS_CACHE_URL}health" >/dev/null 2>&1 && ok "cache server $GHA_RUNNERS_CACHE_URL" || bad "cache server $GHA_RUNNERS_CACHE_URL"
  else skip "cache server (GHA_RUNNERS_CACHE_URL not configured)"; fi

  echo "inner docker disk: $(sudo du -sh /var/lib/docker 2>/dev/null | cut -f1)"
  echo "self-test: $fails failure(s) in $(( $(date +%s) - t0 ))s"
  [ -n "${SELFTEST_HOLD:-}" ] && sleep "$SELFTEST_HOLD"
  exit "$fails"
fi

# --- 4b. one job.
[ -n "${ACTIONS_RUNNER_INPUT_JITCONFIG:-}" ] || { echo "no JIT config given (ACTIONS_RUNNER_INPUT_JITCONFIG)" >&2; exit 1; }
cd /home/runner
exec ./run.sh
