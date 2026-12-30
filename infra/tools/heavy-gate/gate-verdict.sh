#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-verdict.sh <head-dir> <base-dir> [<docker-dir>]: the verdict of a heavy-run gate, from the
# directories gate-job.sh wrote. It prints the failures only the head has and those only the
# base has, then VERDICT GREEN (exit 0) or VERDICT RED (exit 1). GREEN needs every side to have
# run to the end, no GATE-BLIND line on the head or the Docker job, no failure the base lacks
# and, when the head ran infra, a Docker job with no failure. A test that could not run is never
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
if [ -n "$docker" ]; then
  [ -f "$docker/infra-docker.fails" ] || red "the Docker job ran no infra-docker"
  [ -s "$docker/infra-docker.blind" ] && red "the Docker job has GATE-BLIND lines"
  [ -s "$docker/infra-docker.fails" ] && { cat "$docker/infra-docker.fails"; red "the Docker tests fail"; }
elif [ -f "$head/infra.fails" ]; then
  red "the head ran infra and no Docker job ran its Docker tests"
fi
echo "VERDICT $verdict"
[ $verdict = GREEN ]
