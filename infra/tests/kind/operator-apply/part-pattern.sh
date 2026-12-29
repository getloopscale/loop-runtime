#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# part-pattern.sh <list> <part>: prints the `go test -run` pattern of part <part> of the kind
# tests, from <list> (operators/internal/kindtest/testdata/kind-shards.tsv): the tests the list
# puts in that part, and TestMutationsAreCaught when the part has mutants.
# part-pattern.sh --mutants <list> <part>: prints the names of the part's mutants, one per
# line, for MUTATIONTEST_ONLY.
#
# The list gives each test and each mutant one part, by the time each took (longest first, to
# the part with the least so far). A blind split by index put the 110 s canary test and two of
# the slowest mutants in one part: 215 s of go test there, 58 to 90 s in the others (run
# 52573160228). releaseprop.TestKindShardsSplitTheTestsOnce holds the list to the tests and
# mutants of operators/internal/kindtest, each in exactly one part.
set -euo pipefail

mode=tests
if [[ "${1:-}" == --mutants ]]; then
  mode=mutants
  shift
fi
(( $# == 2 )) || { echo "usage: part-pattern.sh [--mutants] <list> <part>" >&2; exit 2; }
list="$1" part="$2"
[[ "$part" =~ ^[0-9]+$ ]] || { echo "part-pattern.sh: part '$part' is not a whole number" >&2; exit 2; }
[[ -f "$list" ]] || { echo "part-pattern.sh: no list at $list" >&2; exit 2; }

mutants=TestMutationsAreCaught
rows=$(awk -F'\t' -v p="$part" '!/^#/ && NF && $1 == p { print $2 }' "$list")
[[ -n "$rows" ]] || { echo "part-pattern.sh: $list gives part $part nothing" >&2; exit 1; }

if [[ "$mode" == mutants ]]; then
  # The prefix ends at the first slash: a mutant's name may hold one.
  { grep "^${mutants}/" <<<"$rows" || [ $? -eq 1 ]; } | sed "s|^${mutants}/||"
  exit 0
fi
names=()
while IFS= read -r row; do
  [[ "$row" == "$mutants"/* ]] || names+=("$row")
done <<<"$rows"
grep -q "^${mutants}/" <<<"$rows" && names+=("$mutants")
printf '^(%s)$\n' "$(IFS='|'; echo "${names[*]}")"
