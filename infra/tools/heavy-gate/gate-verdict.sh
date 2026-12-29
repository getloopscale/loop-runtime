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
set -uo pipefail
[ $# -ge 2 ] && [ $# -le 3 ] || { echo "usage: gate-verdict.sh <head-dir> <base-dir> [<docker-dir>]" >&2; exit 2; }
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
  if [ ! -f "$base/$s.fails" ]; then
    red "the base ran no $s"
    continue
  fi
  only=$(comm -13 "$base/$s.fails" "$f")
  echo "head-only $s:"
  [ -z "$only" ] || { echo "$only"; red "$s fails on the head and not on the base"; }
  echo "base-only $s:"
  comm -23 "$base/$s.fails" "$f"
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
echo "VERDICT $verdict"
[ $verdict = GREEN ]
