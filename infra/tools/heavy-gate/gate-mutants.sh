#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-mutants.sh: the mutants of operators/ a head's changes reach, for the heavy-run gate (#1976).
#
#   gate-mutants.sh reach <root>   one line per package with mutants (TestMutationsAreCaught)
#                                  whose tests read a file <root>/node_modules/.gate-changed-files
#                                  lists, and the first such file: "run <pkg> <file>", or
#                                  "defer <pkg> <file>" for a package whose mutants are behind the
#                                  kind build tag, which operator-apply-kind runs
#   gate-mutants.sh plan <root>    one line per job the gate runs for the "run" packages,
#                                  "<pkg> <shard>": the shards ci.yml's operator-admission matrix
#                                  gives the package (MUTATIONTEST_SHARD i/N), or "-" for one it
#                                  runs whole, as every package its matrix does not split
#
# What a package's tests read: the Go source of the package and of what its tests import, and a
# file outside Go that its tests name by a relative path, as a mutant's Edit names a chart
# template. Paths are relative to <root>. It exits 2, saying why, when it cannot tell.
set -euo pipefail
[ $# = 2 ] || { echo "usage: gate-mutants.sh reach|plan <root>" >&2; exit 2; }
cmd=$1 root=$(cd "$2" && pwd)
# GATE_CHANGED_FILES names another list, one path per line, as the merge queue gives it
# (.github/scripts/scoped_mutants.sh).
list=${GATE_CHANGED_FILES:-$root/node_modules/.gate-changed-files}
[ -f "$list" ] || { echo "gate-mutants.sh: no list of the files the head changes ($list)" >&2; exit 2; }

reach() {
  local pkg dir dirs path f changed=() reads tags verb
  mapfile -t changed < <(grep -v '^$' "$list" || [ $? = 1 ])
  [ "${#changed[@]}" -gt 0 ] || return 0
  cd "$root/operators"
  while read -r pkg; do
    tags="" verb=run
    if grep -qx '//go:build kind' "$pkg/mutation_test.go"; then tags=kind verb=defer; fi
    # go list on its own, so its failure is not lost in a pipeline; without VCS stamping, since
    # the gate's tree is an archive with no .git.
    dirs=$(go list -buildvcs=false -tags "$tags" -deps -test -f '{{.Dir}}' "./$pkg") ||
      { echo "gate-mutants.sh: cannot list what the tests of operators/$pkg read" >&2; exit 2; }
    reads=$(
      while read -r dir; do
        [[ $dir == "$root/"* ]] && echo "${dir#"$root"/}/"
      done <<< "$dirs"
      # grep exits 1 when the tests name no such file, which is no error.
      { grep -ohE '"[^"]+[.](yaml|yml|json|tpl|gotmpl|sh|txt)"' "$pkg"/*_test.go || [ $? = 1 ]; } | tr -d '"' | while read -r path; do
        f=$(realpath -m "$pkg/$path") && [[ $f == "$root/"* ]] && echo "${f#"$root"/}"
      done
    ) || { echo "gate-mutants.sh: cannot list what the tests of operators/$pkg read" >&2; exit 2; }
    for f in "${changed[@]}"; do
      if grep -qxF -- "$f" <<< "$reads" || grep -qxF -- "$(dirname "$f")/" <<< "$reads"; then
        echo "$verb $pkg $f"
        break
      fi
    done
  done < <(grep -rlE --include=mutation_test.go '^func TestMutationsAreCaught' . | xargs -r -n 1 dirname | sed 's|^\./||' | sort)
}

plan() {
  local matrix pkg shards shard
  matrix=$(yq -r '.jobs."operator-admission".strategy.matrix.include[] | select(.mutants) | [.packages, .mutants] | @tsv' "$root/.github/workflows/ci.yml") ||
    { echo "gate-mutants.sh: cannot read the operator-admission matrix of ci.yml" >&2; exit 2; }
  reach | awk '$1 == "run" { print $2 }' | while read -r pkg; do
    shards=$(awk -F '\t' -v p="./$pkg/" '$1 == p { print $2 }' <<< "$matrix")
    if [ -z "$shards" ]; then shards=-; fi
    while read -r shard; do echo "$pkg $shard"; done <<< "$shards"
  done
}

case $cmd in
reach) reach ;;
plan) plan ;;
*) echo "usage: gate-mutants.sh reach|plan <root>" >&2; exit 2 ;;
esac
