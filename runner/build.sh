#!/usr/bin/env bash
# Build the runner image on the host (its native platform: arm64 or amd64).
# Settings: GHA_RUNNERS_IMAGE, GHA_RUNNERS_RUNNER_VERSION (see gha-runners.env.example).
# Run: sudo bash runner/build.sh   (or as a user in the docker group)
set -euo pipefail
cd "$(dirname "$0")/.."
. lib/env.sh; gha_load_env

IMAGE=${GHA_RUNNERS_IMAGE:-localhost/gha-runner:dev}
RUNNER_VERSION=${GHA_RUNNERS_RUNNER_VERSION:-2.338.2}

t0=$(date +%s)
docker build --build-arg RUNNER_VERSION="$RUNNER_VERSION" \
  --progress=plain -t "$IMAGE" -f runner/Containerfile .
echo "built $IMAGE (runner $RUNNER_VERSION) in $(( $(date +%s) - t0 ))s;" \
  "size $(docker image inspect -f '{{.Size}}' "$IMAGE" | awk '{printf "%.2f GB", $1/1e9}')"
