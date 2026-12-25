#!/usr/bin/env bash
# Host prerequisites for gha-runners (arm64 or x86_64 Ubuntu 24.04 with Docker from Docker's apt repo).
#   1. QEMU binfmt handlers (x86_64 on arm64 hosts) with the F (fix-binary) flag (persist across reboots)
#   2. Sysbox CE (sha256-verified .deb): runs runner containers with Docker inside, without --privileged
#   3. gha-runners.slice: one parent cgroup capping all runner containers together
#   4. Smoke tests (alpine only)
#
# Safe on a host that already runs other containers:
#   - The Sysbox installer adds the sysbox-runc runtime to /etc/docker/daemon.json and reloads Docker
#     with SIGHUP; it does not restart Docker while containers exist.
#   - Its pre-install check refuses to proceed while containers exist unless daemon.json already has
#     "bip" and "default-address-pools". If they are missing, this script sets bip to docker0's
#     CURRENT address (no change) and the pool to GHA_RUNNERS_DOCKER_ADDRESS_POOL (used only for
#     networks created after the next Docker restart). Running containers and networks are untouched.
#   - If the installer adds its own bip/pool defaults anyway, they are removed again (they can clash
#     with existing networks on the next Docker restart).
#   - daemon.json is backed up first; containers running before/after are compared at the end.
#
# Settings: see gha-runners.env.example.   Run: sudo bash host/setup.sh   Log: ./gha-runners-setup-<host>-<time>.log
set -euo pipefail
. "$(dirname "$0")/../lib/env.sh"; gha_load_env

SYSBOX_VERSION=0.7.2
case "$(uname -m)" in
  aarch64) ARCH=arm64; SYSBOX_SHA256=b565c1ae4fbd4df4892e771edf121e4308db5b4699402b45768d00cda52ea2e9 ;;
  x86_64)  ARCH=amd64; SYSBOX_SHA256=50cde0e1124c2f028792ca66ab6b3949730ec38768dca1ef93d669802275ddd9 ;;
  *) echo "unsupported architecture $(uname -m) (supported: aarch64, x86_64)" >&2; exit 1 ;;
esac
SYSBOX_DEB="sysbox-ce_${SYSBOX_VERSION}.linux_${ARCH}.deb"
SYSBOX_URL="https://github.com/nestybox/sysbox/releases/download/v${SYSBOX_VERSION}/${SYSBOX_DEB}"

SLICE_CPU_QUOTA=${GHA_RUNNERS_SLICE_CPU_QUOTA:-300%}
SLICE_MEMORY_MAX=${GHA_RUNNERS_SLICE_MEMORY_MAX:-14G}
SLICE_CPU_WEIGHT=${GHA_RUNNERS_SLICE_CPU_WEIGHT:-20}
SLICE_IO_WEIGHT=${GHA_RUNNERS_SLICE_IO_WEIGHT:-10}
NEW_POOL=${GHA_RUNNERS_DOCKER_ADDRESS_POOL:-10.200.0.0/16}

LOG="gha-runners-setup-$(hostname -s)-$(date +%Y%m%d-%H%M%S).log"
exec > >(tee "$LOG") 2>&1
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"; gha_chown_back "$LOG"' EXIT

say()  { printf '\n>>> %s\n' "$*"; }
die()  { printf '\n!!! ABORT: %s\n' "$*"; exit 1; }
ok()   { printf '    ok: %s\n' "$*"; }

# ---------------------------------------------------------------- preflight
say "Preflight checks"
[[ $EUID -eq 0 ]] || die "run with sudo"
echo "    settings file: ${GHA_RUNNERS_ENV_LOADED:-none (defaults/environment only)}"
command -v jq >/dev/null || { apt-get update -qq && apt-get install -y -qq jq >/dev/null; }
. /etc/os-release
[[ $ID == ubuntu && $VERSION_ID == 24.04 ]] || die "expected Ubuntu 24.04, got $PRETTY_NAME"
kver=$(uname -r | cut -d- -f1)
[[ $(printf '%s\n6.8\n' "$kver" | sort -V | head -1) == 6.8 ]] || die "kernel $kver < 6.8"
[[ $(stat -fc %T /sys/fs/cgroup) == cgroup2fs ]] || die "cgroup v2 not active"
command -v docker >/dev/null || die "docker not installed"
[[ $(readlink -f "$(command -v docker)") != /snap/* ]] || die "docker is a snap; Sysbox needs Docker from Docker's apt repo"
systemctl is-active --quiet docker || die "docker service not active"
[[ $(docker info -f '{{.CgroupDriver}}') == systemd ]] || die "docker cgroup driver is not systemd (needed for --cgroup-parent=gha-runners.slice)"
if dpkg -s sysbox-ce >/dev/null 2>&1; then
  have=$(dpkg-query -W -f='${Version}' sysbox-ce)
  [[ $have == ${SYSBOX_VERSION}* ]] || die "sysbox-ce $have already installed; uninstall first (apt-get purge sysbox-ce)"
  if [[ $(dpkg-query -W -f='${Status}' sysbox-ce) == "install ok installed" ]]; then SKIP_SYSBOX=1; else RESUME_SYSBOX=1; fi
fi
ok "Ubuntu $VERSION_ID, kernel $(uname -r), cgroup v2, docker $(docker version -f '{{.Server.Version}}'), / free $(df -h --output=avail / | tail -1 | tr -d ' ')"

# ---------------------------------------------------------------- snapshot
say "Snapshot before changes"
docker ps --format '{{.Names}}' | sort > "$WORK/running-before"
echo "    running containers: $(wc -l < "$WORK/running-before")"
docker ps -q | xargs -r docker inspect --format '    {{.Name}} restart={{.HostConfig.RestartPolicy.Name}}'
if [[ -f /etc/docker/daemon.json ]]; then
  cp -a /etc/docker/daemon.json "/etc/docker/daemon.json.bak-gha-runners-$(date +%Y%m%d-%H%M%S)"
  cp /etc/docker/daemon.json "$WORK/daemon.before"
  ok "backed up /etc/docker/daemon.json"
else
  echo '{}' > "$WORK/daemon.before"
  echo "    no /etc/docker/daemon.json yet"
fi

# ---------------------------------------------------------------- docker network settings
if ! jq -e 'has("bip") and has("default-address-pools")' "$WORK/daemon.before" >/dev/null; then
  cur_bip=$(ip -4 -o addr show dev docker0 | awk '{print $4}')
  [[ $cur_bip =~ ^[0-9.]+/[0-9]+$ ]] || die "could not read docker0's address"
  pool_prefix=$(echo "$NEW_POOL" | cut -d. -f1-2)
  ip route | grep -q "^${pool_prefix//./\\.}\." && die "$NEW_POOL overlaps an existing route; set GHA_RUNNERS_DOCKER_ADDRESS_POOL"
  docker network ls -q | xargs -r docker network inspect --format '{{range .IPAM.Config}}{{.Subnet}} {{end}}' \
    | grep -q "${pool_prefix//./\\.}\." && die "$NEW_POOL is used by a docker network; set GHA_RUNNERS_DOCKER_ADDRESS_POOL"
  PLAN_DAEMON=1
  echo "    daemon.json will get what it lacks of: bip=$cur_bip (unchanged), default-address-pools=$NEW_POOL size 24 (future networks only)"
fi

if [[ -z ${SKIP_SYSBOX:-} ]]; then
  read -r -p $'\nProceed with daemon.json network settings + qemu-user-static + Sysbox install (Docker reload, no restart)? [y/N] ' ans
  [[ $ans == [yY]* ]] || die "cancelled by user"
fi

if [[ -n ${PLAN_DAEMON:-} ]]; then
  say "0/4 daemon.json network settings"
  # "+ .": a value that is already in daemon.json wins; only the missing one is added.
  # --indent 4: the Sysbox installer's pre-check greps for indented keys.
  jq --indent 4 --arg bip "$cur_bip" --arg pool "$NEW_POOL" \
     '{"bip": $bip, "default-address-pools": [{"base": $pool, "size": 24}]} + .' \
     "$WORK/daemon.before" > "$WORK/daemon.new"
  mkdir -p /etc/docker
  cat "$WORK/daemon.new" > /etc/docker/daemon.json
  cp "$WORK/daemon.new" "$WORK/daemon.before"
  sed 's/^/    /' /etc/docker/daemon.json
  ok "written (takes effect only on the next Docker restart; bip is the same as now)"
fi

# ---------------------------------------------------------------- 1. binfmt
say "1/4 QEMU x86_64 binfmt (qemu-user-static)"
apt-get update -qq
apt-get install -y -qq jq qemu-user-static >/dev/null
systemctl restart systemd-binfmt
if [[ $ARCH == arm64 ]]; then
  f=/proc/sys/fs/binfmt_misc/qemu-x86_64
  [[ -f $f ]] || die "$f not registered after installing qemu-user-static"
  sed 's/^/    /' "$f"
  grep -Eq '^flags: .*F' "$f" || die "qemu-x86_64 handler lacks the F flag; it won't work inside containers"
  ok "qemu-x86_64 registered with F flag"
else
  ok "x86_64 host: x64 runs natively (QEMU handlers for other architectures installed)"
fi

# ---------------------------------------------------------------- 2. sysbox
if [[ -z ${SKIP_SYSBOX:-} ]]; then
  say "2/4 Sysbox CE ${SYSBOX_VERSION}"
  curl -fsSL -o "$WORK/$SYSBOX_DEB" "$SYSBOX_URL"
  echo "$SYSBOX_SHA256  $WORK/$SYSBOX_DEB" | sha256sum -c - || die "sha256 mismatch for $SYSBOX_DEB"
  # apt in step 1 may already have finished a half-configured sysbox-ce (apt configures pending packages).
  if [[ $(dpkg-query -W -f='${Status}' sysbox-ce 2>/dev/null) == "install ok installed" ]]; then
    echo "    sysbox-ce is already installed and configured"
  elif [[ -n ${RESUME_SYSBOX:-} ]]; then
    echo "    sysbox-ce is unpacked but not configured (earlier attempt); finishing its setup"
    dpkg --configure sysbox-ce
  else
    apt-get install -y "$WORK/$SYSBOX_DEB"
  fi
else
  say "2/4 Sysbox ${SYSBOX_VERSION} already installed, skipping"
fi
systemctl is-active --quiet sysbox || die "sysbox service not active (journalctl -u sysbox -u sysbox-mgr -u sysbox-fs)"
docker info -f '{{range $k,$v := .Runtimes}}{{$k}} {{end}}' | grep -qw sysbox-runc || die "docker doesn't list the sysbox-runc runtime"
ok "sysbox active; docker runtimes: $(docker info -f '{{range $k,$v := .Runtimes}}{{$k}} {{end}}')"
echo "    daemon.json diff:"
diff <(jq -S . "$WORK/daemon.before") <(jq -S . /etc/docker/daemon.json) | sed 's/^/      /' || true
for key in bip default-address-pools; do
  if jq -e --arg k "$key" 'has($k)' /etc/docker/daemon.json >/dev/null && ! jq -e --arg k "$key" 'has($k)' "$WORK/daemon.before" >/dev/null; then
    jq --arg k "$key" 'del(.[$k])' /etc/docker/daemon.json > "$WORK/daemon.tmp" && cat "$WORK/daemon.tmp" > /etc/docker/daemon.json
    echo "    removed '$key' added by the installer (could clash with existing networks on next Docker restart)"
  fi
done
echo "    final daemon.json:"; jq . /etc/docker/daemon.json | sed 's/^/      /'

say "Containers that were running before but are not now"
sleep 5
docker ps --format '{{.Names}}' | sort > "$WORK/running-after"
down=$(comm -23 "$WORK/running-before" "$WORK/running-after")
if [[ -n $down ]]; then
  echo "$down" | sed 's/^/    DOWN: /'
  echo "    Start them again yourself (e.g. 'docker compose up -d' in their folder, or 'docker start <name>')."
else
  ok "all previously running containers are up"
fi

# ---------------------------------------------------------------- 3. slice
say "3/4 gha-runners.slice"
cat > /etc/systemd/system/gha-runners.slice <<EOF
# Parent cgroup for all gha-runners runner containers (docker --cgroup-parent=gha-runners.slice).
# Caps them together and makes them lose to other services under contention.
# Generated by gha-runners host/setup.sh; edit the GHA_RUNNERS_SLICE_* settings and re-run instead.
[Unit]
Description=gha-runners: ceiling for all runner containers

[Slice]
CPUAccounting=yes
CPUQuota=${SLICE_CPU_QUOTA}
CPUWeight=${SLICE_CPU_WEIGHT}
MemoryAccounting=yes
MemoryMax=${SLICE_MEMORY_MAX}
MemorySwapMax=0
IOAccounting=yes
IOWeight=${SLICE_IO_WEIGHT}
TasksAccounting=yes
EOF
systemctl daemon-reload
systemctl start gha-runners.slice   # never restart: stopping a slice stops every runner in it; daemon-reload re-applies limits
ok "$(systemctl show gha-runners.slice -p CPUQuotaPerSecUSec -p MemoryMax -p CPUWeight -p IOWeight | tr '\n' ' ')"

# ---------------------------------------------------------------- 4. smoke tests
say "4/4 Smoke tests"
t() { local name=$1; shift; printf '    %-48s ' "$name"; if out=$("$@" 2>&1); then echo "PASS  ${out//$'\n'/ | }"; else echo "FAIL  ${out//$'\n'/ | }"; FAILS=$((FAILS+1)); fi; }
FAILS=0
had_alpine=$(docker image inspect alpine:3.20 >/dev/null 2>&1 && echo yes || echo no)
t "runc: native container"               docker run --rm --platform linux/$ARCH alpine:3.20 uname -m
[[ $ARCH == arm64 ]] && t "runc: amd64 container via QEMU" docker run --rm --platform linux/amd64 alpine:3.20 uname -m
t "sysbox: container starts"             docker run --rm --runtime=sysbox-runc --platform linux/$ARCH alpine:3.20 sh -c 'uname -m; id -u'
t "sysbox: root is mapped (not host 0)"  docker run --rm --runtime=sysbox-runc --platform linux/$ARCH alpine:3.20 cat /proc/self/uid_map
t "sysbox: memory.max seen inside"       docker run --rm --runtime=sysbox-runc --memory 256m --platform linux/$ARCH alpine:3.20 cat /sys/fs/cgroup/memory.max
# Sysbox gives every container its own binfmt_misc (kernel >= 6.7), so the host's QEMU handler is not
# visible inside; the runner image ships QEMU and registers it itself. Not tested here.
# Slice placement and limits, checked from the HOST side (inside, the cgroup namespace hides the path).
slice_check() {
  local cid pid cg mem
  cid=$(docker run -d --runtime=sysbox-runc --cgroup-parent=gha-runners.slice --memory 256m --platform linux/$ARCH alpine:3.20 sleep 60)
  pid=$(docker inspect -f '{{.State.Pid}}' "$cid")
  # systemd treats '-' in slice names as nesting: gha-runners.slice lives at /gha.slice/gha-runners.slice.
  # Sysbox adds an init.scope leaf inside the container's cgroup; the limit sits on its parent scope.
  cg=$(cut -d: -f3 "/proc/$pid/cgroup"); cg=${cg%/init.scope}
  mem=$(cat "/sys/fs/cgroup$cg/memory.max" 2>/dev/null || echo unreadable)
  echo "$cg memory.max=$mem slice.memory.max=$(cat /sys/fs/cgroup/gha.slice/gha-runners.slice/memory.max)"
  docker rm -f "$cid" >/dev/null
  [[ $cg == /gha.slice/gha-runners.slice/docker-*.scope && $mem == 268435456 ]]
}
t "sysbox: placed in gha-runners.slice"  slice_check
[[ $had_alpine == no ]] && docker image rm alpine:3.20 >/dev/null 2>&1 || true   # only remove it if this script pulled it

say "Done. Failures: $FAILS"
echo "Log written to: $PWD/$LOG"
echo "Next: sudo bash test/isolation.sh (builds the runner image and self-tests it under Sysbox)."
exit "$FAILS"
