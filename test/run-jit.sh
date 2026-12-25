#!/usr/bin/env bash
# Run single-use runners from a file of JIT configs (see test/jit-configs.sh), at most
# GHA_RUNNERS_MAX_RUNNERS at a time, each under Sysbox with the per-runner limits in gha-runners.slice.
# Manual testing aid until the controller exists. Each runner takes one job and exits; its container
# and inner Docker volume are then removed. A runner that gets no job within GHA_RUNNERS_IDLE_TIMEOUT
# seconds is removed too. Ctrl-C removes all runners started by this script.
#
# Run: sudo bash test/run-jit.sh jit.txt
# Output: ./gha-runners-jit-<time>/ with one log per runner and summary.tsv
#   (runner, job, exit code, seconds, peak memory, peak pids, inner docker volume size)
set -euo pipefail
cd "$(dirname "$0")/.."
. lib/env.sh; gha_load_env
file=$(realpath "${1:?usage: sudo bash test/run-jit.sh <jit-config-file>}")

IMAGE=${GHA_RUNNERS_IMAGE:-localhost/gha-runner:dev}
MAX=${GHA_RUNNERS_MAX_RUNNERS:-2}
IDLE=${GHA_RUNNERS_IDLE_TIMEOUT:-1800}
LIMITS=(--cpus "${GHA_RUNNERS_RUNNER_CPUS:-2}" --memory "${GHA_RUNNERS_RUNNER_MEMORY:-7g}"
        --memory-swap "${GHA_RUNNERS_RUNNER_MEMORY:-7g}" --pids-limit "${GHA_RUNNERS_RUNNER_PIDS:-8192}"
        --shm-size "${GHA_RUNNERS_RUNNER_SHM:-2g}" --cpu-shares "${GHA_RUNNERS_RUNNER_CPU_SHARES:-256}")
RUNTIME_ENV=()
for v in GHA_RUNNERS_MIRROR_DOCKER GHA_RUNNERS_MIRROR_GHCR GHA_RUNNERS_CACHE_URL; do
  [[ -n ${!v:-} ]] && RUNTIME_ENV+=(-e "$v=${!v}")
done

[[ $EUID -eq 0 ]] || { echo "run with sudo" >&2; exit 1; }
docker image inspect "$IMAGE" >/dev/null 2>&1 || { echo "$IMAGE not found; run runner/build.sh" >&2; exit 1; }
systemctl is-active --quiet gha-runners.slice || systemctl start gha-runners.slice
OUT="$PWD/gha-runners-jit-$(date +%Y%m%d-%H%M%S)"; mkdir -p "$OUT"
printf 'runner\tjob\texit\tseconds\tmem_peak_gb\tpids_peak\tinner_docker\n' > "$OUT/summary.tsv"
log() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*"; }

cleanup() {
  trap - INT TERM
  log "stopping: removing runners started by this script"
  docker ps -aq --filter "label=io.gha-runners.run=$(basename "$OUT")" | xargs -r docker rm -f -v >/dev/null
  gha_chown_back "$OUT"
  exit 130
}
trap cleanup INT TERM

run_one() {
  local n=$1 jit=$2 name cid scope t0 peak=0 pids=0 v job code vol size
  name="gha-runners-jit-$n-$$"
  t0=$(date +%s)
  ACTIONS_RUNNER_INPUT_JITCONFIG=$jit docker run -d --name "$name" --runtime=sysbox-runc \
    --cgroup-parent=gha-runners.slice "${LIMITS[@]}" "${RUNTIME_ENV[@]}" \
    --label io.gha-runners.managed=true --label "io.gha-runners.run=$(basename "$OUT")" \
    -e ACTIONS_RUNNER_INPUT_JITCONFIG "$IMAGE" >/dev/null
  cid=$(docker inspect -f '{{.Id}}' "$name")
  scope=/sys/fs/cgroup/gha.slice/gha-runners.slice/docker-$cid.scope
  vol=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/docker"}}{{.Source}}{{end}}{{end}}' "$name")
  log "runner $n started (${cid:0:12})"
  # Sample peaks while it runs (the cgroup disappears when the container exits).
  while [[ $(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null) == true ]]; do
    v=$(cat "$scope/memory.peak" 2>/dev/null || echo 0); (( v > peak )) && peak=$v
    v=$(cat "$scope/pids.peak" 2>/dev/null || echo 0); (( v > pids )) && pids=$v
    [[ -n $vol ]] && size=$(du -sh "$vol" 2>/dev/null | cut -f1)
    if (( $(date +%s) - t0 > IDLE )) && ! docker logs "$name" 2>&1 | grep -q 'Running job'; then
      log "runner $n got no job within ${IDLE}s, removing"; docker rm -f -v "$name" >/dev/null; break
    fi
    sleep 5
  done
  code=$(docker inspect -f '{{.State.ExitCode}}' "$name" 2>/dev/null || echo idle)
  docker logs "$name" > "$OUT/runner-$n.log" 2>&1 || true
  job=$(sed -n 's/.*Running job: //p' "$OUT/runner-$n.log" | head -1 | tr -d '\r')
  docker rm -f -v "$name" >/dev/null 2>&1 || true
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$n" "${job:-none}" "$code" "$(( $(date +%s) - t0 ))" \
    "$(awk -v b="$peak" 'BEGIN{printf "%.2f", b/1e9}')" "$pids" "${size:-?}" >> "$OUT/summary.tsv"
  log "runner $n done: job '${job:-none}', exit $code, $(( $(date +%s) - t0 ))s, peak $(awk -v b="$peak" 'BEGIN{printf "%.2f GB", b/1e9}')"
}

mapfile -t JITS < <(grep -v '^[[:space:]]*$' "$file")
log "${#JITS[@]} JIT config(s), up to $MAX at a time, image $IMAGE, limits: ${LIMITS[*]}"
n=0
for jit in "${JITS[@]}"; do
  while (( $(jobs -rp | wc -l) >= MAX )); do wait -n || true; done
  n=$((n+1)); run_one "$n" "$jit" &
  sleep 2
done
wait
log "all runners finished"
column -t -s $'\t' "$OUT/summary.tsv"
gha_chown_back "$OUT"
echo "Logs: $OUT"
