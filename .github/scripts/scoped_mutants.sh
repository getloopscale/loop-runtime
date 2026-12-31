#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# scoped_mutants.sh: the mutants a merge group runs, only where its changes reach them. Outside
# the merge queue (a push, a dispatch, the nightly run) the changes are "all" and every mutant
# runs; the nightly run is where a mutant the queue left out is caught.
#
#   scoped_mutants.sh operators <root> <changes|all> <run|-> <package>...
#       From <root>/operators: go test -count=1 -v of the packages, as ci.yml's operator-admission
#       shard runs them (-run <run> unless "-"). A package whose mutants (TestMutationsAreCaught)
#       read no changed file, as infra/tools/heavy-gate/gate-mutants.sh reach tells, runs without
#       them; in a shard that runs only the mutants, it does not run at all.
#   scoped_mutants.sh api-guards <changes|all>
#       Prints "run" when the workflow run guards' mutants (api/tests/integration,
#       TestWorkflowRunGuardsAreEachHeldByATest) can see the change: they edit the migrations and
#       run the integration tests over the database code. "skip" otherwise.
#
# <changes> is a file of "<status>\t<path>" lines, git's A, M and D. A file that cannot be read
# fails the script: it never narrows on a doubt.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
mutants_only='^TestMutationsAreCaught$'

paths() {
  [ -r "$1" ] || { echo "scoped_mutants.sh: cannot read the changes $1" >&2; exit 2; }
  awk -F '\t' 'NF >= 2 { print $2 }' "$1"
}

case ${1:-} in
operators)
  [ $# -ge 5 ] || { echo "usage: scoped_mutants.sh operators <root> <changes|all> <run|-> <package>..." >&2; exit 2; }
  root=$2 changes=$3 run=$4
  shift 4
  run_args=()
  [ "$run" = - ] || [ -z "$run" ] || run_args=(-run "$run")
  if [ "$changes" = all ]; then
    exec go test -count=1 -v "${run_args[@]}" "$@"
  fi
  list=$(mktemp)
  paths "$changes" > "$list"
  reach=$(GATE_CHANGED_FILES=$list bash "$here/../../infra/tools/heavy-gate/gate-mutants.sh" reach "$root") ||
    { echo "scoped_mutants.sh: gate-mutants.sh cannot tell which mutants the merge group reaches" >&2; exit 2; }
  rm -f "$list"
  reached=() left=()
  for pattern in "$@"; do
    base=${pattern#./}
    base=${base%/...}
    base=${base%/}
    hit=false
    while read -r verb pkg _; do
      [ "$verb" = run ] || continue
      if [ "$pkg" = "$base" ] || { [[ $pattern == */... ]] && [[ $pkg == "$base"/* ]]; }; then hit=true; fi
    done <<< "$reach"
    if [ "$hit" = true ]; then reached+=("$pattern"); else left+=("$pattern"); fi
  done
  rc=0
  if [ "${#reached[@]}" -gt 0 ]; then
    echo "scoped_mutants.sh: the merge group reaches the mutants of ${reached[*]}"
    go test -count=1 -v "${run_args[@]}" "${reached[@]}" || rc=1
  fi
  if [ "${#left[@]}" -gt 0 ]; then
    echo "scoped_mutants.sh: the merge group reaches no mutant of ${left[*]}; the nightly run runs them"
    if [ "$run" != "$mutants_only" ]; then
      go test -count=1 -v "${run_args[@]}" -skip "$mutants_only" "${left[@]}" || rc=1
    fi
  fi
  exit "$rc" ;;
api-guards)
  [ $# = 2 ] || { echo "usage: scoped_mutants.sh api-guards <changes|all>" >&2; exit 2; }
  if [ "$2" = all ]; then echo run; exit 0; fi
  changed=$(paths "$2")
  if grep -qE '^api/(internal/db|tests/integration)/' <<< "$changed"; then echo run; else echo skip; fi ;;
*)
  echo "usage: scoped_mutants.sh operators|api-guards ..." >&2
  exit 2 ;;
esac
