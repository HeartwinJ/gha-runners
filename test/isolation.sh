#!/usr/bin/env bash
# Build the runner image and run its self-test inside Sysbox (no --privileged), with the configured
# per-runner limits, under gha-runners.slice. No GitHub connection needed.
# Also measures: where the runner's inner /var/lib/docker lands on the host, peak memory, and whether
# `docker rm -v` leaves anything behind (Sysbox issue #576).
#
# Touches only what it creates: the image (kept), container gha-runners-selftest and its anonymous
# volume (both removed at the end).
# Settings: see gha-runners.env.example.   Run: sudo bash test/isolation.sh   Log: ./gha-runners-isolation-<host>-<time>.log
#   GHA_RUNNERS_SKIP_BUILD=1   reuse the existing image
set -euo pipefail
cd "$(dirname "$0")/.."
. lib/env.sh; gha_load_env

IMAGE=${GHA_RUNNERS_IMAGE:-localhost/gha-runner:dev}
NAME=gha-runners-selftest
LIMITS=(--cpus "${GHA_RUNNERS_RUNNER_CPUS:-2}" --memory "${GHA_RUNNERS_RUNNER_MEMORY:-7g}"
        --memory-swap "${GHA_RUNNERS_RUNNER_MEMORY:-7g}" --pids-limit "${GHA_RUNNERS_RUNNER_PIDS:-8192}"
        --shm-size "${GHA_RUNNERS_RUNNER_SHM:-2g}" --cpu-shares "${GHA_RUNNERS_RUNNER_CPU_SHARES:-256}")
RUNTIME_ENV=()
for v in GHA_RUNNERS_MIRROR_DOCKER GHA_RUNNERS_MIRROR_GHCR GHA_RUNNERS_CACHE_URL; do
  [[ -n ${!v:-} ]] && RUNTIME_ENV+=(-e "$v=${!v}")
done

LOG="$PWD/gha-runners-isolation-$(hostname -s)-$(date +%Y%m%d-%H%M%S).log"
exec > >(tee "$LOG") 2>&1
trap 'gha_chown_back "$LOG"' EXIT
say() { printf '\n>>> %s\n' "$*"; }
die() { printf '\n!!! ABORT: %s\n' "$*"; exit 1; }
ok()  { printf '    ok: %s\n' "$*"; }
sysbox_du() { du -sx /var/lib/sysbox 2>/dev/null | cut -f1 || true; }   # KiB

say "Preflight"
[[ $EUID -eq 0 ]] || die "run with sudo"
echo "    settings file: ${GHA_RUNNERS_ENV_LOADED:-none (defaults/environment only)}"
systemctl is-active --quiet sysbox || die "sysbox not active (run host/setup.sh)"
systemctl is-active --quiet gha-runners.slice || systemctl start gha-runners.slice
docker inspect "$NAME" >/dev/null 2>&1 && die "container $NAME already exists; remove it: docker rm -f -v $NAME"
ok "sysbox active, slice ready; / free: $(df -h --output=avail / | tail -1 | tr -d ' ')"

if [[ ${GHA_RUNNERS_SKIP_BUILD:-} == 1 ]]; then
  say "Using existing $IMAGE"
  docker image inspect "$IMAGE" >/dev/null 2>&1 || die "$IMAGE not found; run without GHA_RUNNERS_SKIP_BUILD"
else
  say "Build $IMAGE"
  bash runner/build.sh 2>&1 || die "image build failed"
fi

say "Disk before run"
df -h / | sed 's/^/    /'
before_sysbox=$(sysbox_du); echo "    /var/lib/sysbox: ${before_sysbox:-absent} KiB"

say "Run self-test in Sysbox: ${LIMITS[*]} --cgroup-parent=gha-runners.slice"
docker run -d --name "$NAME" --runtime=sysbox-runc --cgroup-parent=gha-runners.slice "${LIMITS[@]}" \
  --label io.gha-runners.managed=true "${RUNTIME_ENV[@]}" -e SELFTEST_HOLD=900 \
  "$IMAGE" self-test >/dev/null
cid=$(docker inspect -f '{{.Id}}' "$NAME"); pid=$(docker inspect -f '{{.State.Pid}}' "$NAME")
ok "container ${cid:0:12}, host pid $pid runs as host uid $(stat -c %u /proc/$pid)"

# Follow output until the summary line (or the container exits / 25 min pass).
deadline=$(( $(date +%s) + 1500 ))
while :; do
  if docker logs "$NAME" 2>&1 | grep -q '^self-test: [0-9]* failure'; then break; fi
  [[ $(docker inspect -f '{{.State.Running}}' "$NAME") == true ]] || break
  (( $(date +%s) < deadline )) || { echo "    timed out waiting for self-test"; break; }
  sleep 5
done
say "Self-test output"
docker logs "$NAME" 2>&1 | sed 's/^/    /'
fails=$(docker logs "$NAME" 2>&1 | sed -n 's/^self-test: \([0-9]*\) failure.*/\1/p' | tail -1)

say "Measurements (container still alive)"
scope=/sys/fs/cgroup/gha.slice/gha-runners.slice/docker-$cid.scope
echo "    cgroup: $scope"
echo "    memory.max=$(cat "$scope/memory.max" 2>/dev/null) memory.peak=$(awk '{printf "%.2f GB", $1/1e9}' "$scope/memory.peak" 2>/dev/null) cpu.max=$(cat "$scope/cpu.max" 2>/dev/null) pids.peak=$(cat "$scope/pids.peak" 2>/dev/null)"
echo "    mounts:"
docker inspect -f '{{range .Mounts}}      {{.Type}} {{.Name}} {{.Source}} -> {{.Destination}}{{"\n"}}{{end}}' "$NAME"
vol_src=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/docker"}}{{.Source}}{{end}}{{end}}' "$NAME")
vol_name=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/docker"}}{{.Name}}{{end}}{{end}}' "$NAME")
[[ -n $vol_src ]] && echo "    anonymous volume size: $(du -sh "$vol_src" 2>/dev/null | cut -f1)"
after_sysbox=$(sysbox_du); echo "    /var/lib/sysbox: ${after_sysbox:-absent} KiB (before: ${before_sysbox:-absent})"
df -h / | tail -1 | sed 's/^/    during: /'

say "Clean up container + its volume"
docker rm -f -v "$NAME" >/dev/null
sleep 3
if [[ -n $vol_name ]]; then
  docker volume inspect "$vol_name" >/dev/null 2>&1 && echo "    LEFTOVER volume $vol_name" || ok "anonymous volume removed"
fi
left=$(find /var/lib/sysbox -mindepth 2 -maxdepth 2 -name "${cid}*" 2>/dev/null || true)
if [[ -n $left ]]; then echo "    LEFTOVER under /var/lib/sysbox (issue #576):"; echo "$left" | sed 's/^/      /'
else ok "nothing left under /var/lib/sysbox for this container"; fi
echo "    /var/lib/sysbox now: $(sysbox_du) KiB"
df -h / | tail -1 | sed 's/^/    after: /'

say "Done: ${fails:-unknown} self-test failure(s)"
echo "Image $IMAGE kept (remove with: docker image rm $IMAGE)."
echo "Log written to: $LOG"
[[ ${fails:-1} == 0 ]]
