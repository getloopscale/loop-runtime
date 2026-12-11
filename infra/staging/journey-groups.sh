#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# journey-groups.sh <command> <filter>...: runs `<command> <filter>` once for each filter,
# all of them at the same time, and exits 1 when any of them failed. infra/staging/validate.sh
# runs the staging journeys this way, one Ginkgo label filter per group: run one after
# another they took 23 minutes, most of it waiting on builds and rollouts.
#
# Every group runs to its end, whatever the others do. The output of each group is printed
# whole once all have ended, so the lines of two journeys never interleave, followed by one
# summary line per group with its exit code and how long it took.
set -uo pipefail

[[ $# -ge 2 ]] || { echo "usage: journey-groups.sh <command> <filter>..." >&2; exit 2; }
cmd=$1
shift

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
declare -a pids=() filters=("$@")

for i in "${!filters[@]}"; do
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
