#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# journey-groups.sh <command> <filter>...: runs `<command> <filter>` once for each filter,
# all of them at the same time, and exits 1 when any of them failed. infra/validate/validate.sh
# runs the staging journeys this way, one Ginkgo label filter per group: run one after
# another they took 23 minutes, most of it waiting on builds and rollouts.
#
# Every group runs to its end, whatever the others do. The output of each group is printed
# whole once all have ended, so the lines of two journeys never interleave, followed by one
# summary line per group with its exit code and how long it took.
#
# JOURNEY_GROUPS_MAX_PARALLEL caps how many groups run at a time (default: all of them). The
# groups start in the order given, the next one as soon as a running one ends, so the
# longest groups go first.
#
# JOURNEY_GROUPS_WORK_DIR, an empty directory, receives <n>.out while group n runs and
# <n>.result once it ended, so a caller that is stopped still has what each group had printed.
# Without it they go to a temporary directory.
set -uo pipefail

[[ $# -ge 2 ]] || { echo "usage: journey-groups.sh <command> <filter>..." >&2; exit 2; }
cmd=$1
shift
max_parallel=${JOURNEY_GROUPS_MAX_PARALLEL:-$#}
[[ "$max_parallel" =~ ^[1-9][0-9]*$ ]] || { echo "journey-groups.sh: JOURNEY_GROUPS_MAX_PARALLEL is not a positive number: $max_parallel" >&2; exit 2; }

work=${JOURNEY_GROUPS_WORK_DIR:-}
if [[ -z "$work" ]]; then
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
fi
declare -a pids=() filters=("$@")

for i in "${!filters[@]}"; do
  while (( $(jobs -rp | wc -l) >= max_parallel )); do
    wait -n
  done
  (
    start=$SECONDS
    "$cmd" "${filters[$i]}" >"$work/$i.out" 2>&1
    code=$?
    echo "$code $((SECONDS - start))" >"$work/$i.result"
  ) &
  pids+=("$!")
done
wait "${pids[@]}"

failed=0
for i in "${!filters[@]}"; do
  echo "=== journey group $((i + 1)): ${filters[$i]}"
  cat "$work/$i.out"
done
for i in "${!filters[@]}"; do
  read -r code took <"$work/$i.result" || { code=1 took=0; }
  echo "journey group $((i + 1)) (${filters[$i]}) exited $code after ${took}s"
  (( code == 0 )) || failed=1
done
exit "$failed"
