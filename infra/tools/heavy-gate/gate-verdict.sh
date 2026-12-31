#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-verdict.sh <head-dir> <base-dir> [<docker-dir>]: the verdict of a heavy-run gate, from the
# directories gate-job.sh wrote. It prints the failures only the head has and those only the
# base has, then VERDICT GREEN (exit 0) or VERDICT RED (exit 1). GREEN needs every side to have
# run to the end, no GATE-BLIND line on either side or in the Docker job, no failure the base lacks
# and, for infra and api on the head, a Docker job that ran their Docker suites with no failure. A test that could not run is never
# green.
#
# GATE_BASE_CI (gate-base-ci.sh) says whether the base passed CI on GitHub. When it is "green",
# CI ran the base's suites without a failure, so a test that fails on both sides here fails for
# the gate's environment, not for the change: GATE-BLIND, with the test's name. When it is
# "not-green", a failure both sides share is the base's own and the head may keep it.
#
# gate-verdict.sh --head-only <head-dir> [<docker-dir>]: the verdict of the fast gate, which runs
# no base side. Any failure of the head or of its Docker job is RED, as is any GATE-BLIND line;
# GREEN names what the fast gate leaves to the merge queue and the nightly run.
set -uo pipefail
if [ "${1:-}" = --head-only ]; then
  shift
  [ $# -ge 1 ] && [ $# -le 2 ] || { echo "usage: gate-verdict.sh --head-only <head-dir> [<docker-dir>]" >&2; exit 2; }
  verdict=GREEN
  red() { echo "RED: $1"; verdict=RED; }
  for dir in "$@"; do
    [ -f "$dir/gate.done" ] || red "$dir did not run to the end (no gate.done)"
    for f in "$dir"/*.fails; do
      [ -e "$f" ] || { red "$dir has no suite"; break; }
      s=$(basename "$f" .fails)
      [ -s "$dir/$s.blind" ] && red "$s has GATE-BLIND lines ($dir/$s.blind)"
      echo "failures of $s:"
      [ ! -s "$f" ] || { cat "$f"; red "$s fails"; }
    done
  done
  # The infra suites' Docker tests run in the Docker job, and a head that ran infra needs it.
  if [ -f "$1/infra.fails" ] && { [ $# -lt 2 ] || [ ! -f "$2/infra-docker.fails" ]; }; then
    red "the head ran infra and no Docker job ran infra-docker"
  fi
  deferred=$(cat "$1"/*.deferred 2> /dev/null)
  [ -z "$deferred" ] || printf 'deferred to CI:\n%s\n' "$deferred"
  echo "not run by the fast gate: the base side, the mutants and the TLC models (the merge queue and the nightly run run them; heavy-gate.sh start --full runs the first two)"
  echo "VERDICT $verdict"
  [ $verdict = GREEN ]
  exit
fi
[ $# -ge 2 ] && [ $# -le 3 ] || { echo "usage: gate-verdict.sh <head-dir> <base-dir> [<docker-dir>]" >&2; exit 2; }
case ${GATE_BASE_CI-} in
  green | not-green) ;;
  *) echo "gate-verdict.sh: GATE_BASE_CI is '${GATE_BASE_CI-}', want green or not-green (gate-base-ci.sh)" >&2; exit 2 ;;
esac
head=$1 base=$2 docker=${3:-}
verdict=GREEN
red() { echo "RED: $1"; verdict=RED; }

for dir in "$head" "$base" ${docker:+"$docker"}; do
  [ -f "$dir/gate.done" ] || red "$dir did not run to the end (no gate.done)"
done
for f in "$head"/*.fails; do
  [ -e "$f" ] || { red "$head has no suite"; break; }
  s=$(basename "$f" .fails)
  [ -s "$head/$s.blind" ] && red "$s on the head has GATE-BLIND lines ($head/$s.blind)"
  [ -s "$base/$s.blind" ] && red "$s on the base has GATE-BLIND lines ($base/$s.blind): a failure both sides share there proves nothing"
  # The mutants a head's changes reach run on the head alone (mutants-run, the jobs mutants-<n>
  # gate-collect.sh joins, #1976): each of their failures is the head's.
  against=$base/$s.fails
  if [ "$s" = mutants-run ]; then
    against=/dev/null
  elif [ ! -f "$against" ]; then
    red "the base ran no $s"
    continue
  fi
  only=$(comm -13 "$against" "$f")
  echo "head-only $s:"
  [ -z "$only" ] || { echo "$only"; red "$s fails on the head and not on the base"; }
  echo "base-only $s:"
  comm -23 "$against" "$f"
  if [ "$GATE_BASE_CI" = green ]; then
    shared=$(comm -12 "$against" "$f" | sed -n 's/^--- FAIL: //p')
    [ -z "$shared" ] || red "GATE-BLIND: $s fails on both sides, and CI passed the base: the gate's environment is not CI's for $(echo "$shared" | paste -sd ' ' -)"
  fi
done
# The suites of the head whose tests need a Docker daemon, and the Docker job's suite for each:
# infra's Docker tests, and api's tests against PostgreSQL and Gitea, which skip without them.
for pair in infra:infra-docker api:api-db; do
  s=${pair%%:*} d=${pair#*:}
  [ -f "$head/$s.fails" ] || continue
  if [ -z "$docker" ] || [ ! -f "$docker/$d.fails" ]; then
    red "the head ran $s and no Docker job ran $d"
    continue
  fi
  [ -s "$docker/$d.blind" ] && red "the Docker job's $d has GATE-BLIND lines ($docker/$d.blind)"
  [ -s "$docker/$d.fails" ] && { cat "$docker/$d.fails"; red "the Docker job's $d fails"; }
done
# What the gate did not run and left to the PR's CI: never part of a GREEN, only named beside it.
deferred=$(cat "$head"/*.deferred 2>/dev/null)
[ -z "$deferred" ] || printf 'deferred to CI:\n%s\n' "$deferred"
echo "VERDICT $verdict"
[ $verdict = GREEN ]
