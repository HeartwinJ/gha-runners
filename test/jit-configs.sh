#!/usr/bin/env bash
# Generate just-in-time (JIT) runner configs for a repository, one per line, for test/run-jit.sh.
# Manual testing aid until the controller exists. Run it where the GitHub CLI is logged in as a
# repository admin (no token ever goes to the runner host; each config registers one single-use runner).
#
#   test/jit-configs.sh <owner/repo> <count> [extra-label ...]  > jit.txt     # create
#   test/jit-configs.sh <owner/repo> --cleanup                              # delete ALL offline gha-runners-* runners
#     (including generated configs not yet used: run it only when none are waiting to be used)
#
# Runners are named gha-runners-<time>-<n> with labels self-hosted, linux, ARM64 plus the extra labels.
# Workflows target them with e.g. `runs-on: [self-hosted, <extra-label>]`.
# Treat the output like a password: each line lets one runner pick up one job from the repository.
set -euo pipefail
repo=${1:?usage: $0 <owner/repo> <count>|--cleanup [extra-label ...]}; what=${2:?count or --cleanup}; shift 2

if [[ $what == --cleanup ]]; then
  gh api --paginate "repos/$repo/actions/runners" --jq '.runners[] | select(.name|startswith("gha-runners-")) | select(.status=="offline") | "\(.id) \(.name)"' \
  | while read -r id name; do gh api -X DELETE "repos/$repo/actions/runners/$id" && echo "deleted $name" >&2; done
  exit 0
fi

[[ $what =~ ^[0-9]+$ ]] || { echo "count must be a number" >&2; exit 1; }
labels=(self-hosted linux ARM64 "$@")
args=(); for l in "${labels[@]}"; do args+=(-f "labels[]=$l"); done
stamp=$(date +%Y%m%d%H%M%S)
for i in $(seq "$what"); do
  gh api -X POST "repos/$repo/actions/runners/generate-jitconfig" \
    -f name="gha-runners-$stamp-$i" -F runner_group_id=1 -f work_folder=_work "${args[@]}" --jq .encoded_jit_config
done
echo "generated $what JIT config(s) for $repo, labels: ${labels[*]}" >&2
