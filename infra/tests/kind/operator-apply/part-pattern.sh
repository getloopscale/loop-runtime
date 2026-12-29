#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# part-pattern.sh <part> <parts> <skip>: reads the names of the top-level kind tests on stdin
# (`go test -list`), and prints the `go test -run` pattern of part <part> of <parts>: every
# parts-th name of the sorted list, without the names <skip> matches, and always
# TestMutationsAreCaught, whose mutants each part splits by MUTATIONTEST_SHARD. The cell shard
# took 15.8 min p50 on one runner (10 of 10 merge groups, 2026-12-28 and 29): about 336 s of
# guards and 294 s of mutants after 4.5 min of cell set-up. Every part sets up its own cell.
set -euo pipefail

(( $# == 3 )) || { echo "usage: part-pattern.sh <part> <parts> <skip>" >&2; exit 2; }
part="$1" parts="$2" skip="$3"
if ! [[ "$parts" =~ ^[1-9][0-9]*$ && "$part" =~ ^[0-9]+$ ]] || (( part >= parts )); then
  echo "part-pattern.sh: part $part of $parts is not 0 <= part < parts" >&2
  exit 2
fi

mutants=TestMutationsAreCaught
names=()
index=0
while IFS= read -r name; do
  [[ "$name" == "$mutants" || "$name" == TestMain ]] && continue
  if [[ -n "$skip" && "$name" =~ $skip ]]; then
    continue
  fi
  (( index % parts == part )) && names+=("$name")
  (( index += 1 ))
done < <(grep -E '^Test[A-Za-z0-9_]*$' | LC_ALL=C sort -u)
(( index > 0 )) || { echo "part-pattern.sh: no test on stdin" >&2; exit 1; }
names+=("$mutants")
printf '^(%s)$\n' "$(IFS='|'; echo "${names[*]}")"
