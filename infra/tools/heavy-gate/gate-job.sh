#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-job.sh: one side of a heavy-run gate (heavy-gate.sh), run inside the job on a tree of
# loop-runtime at GATE_ROOT (/work by default) that heavy-run made a git commit (HEAVY_RUN_GIT=1).
# GATE_SUITES picks the suites, each writing <suite>.log, <suite>.fails and <suite>.blind there:
#
#   infra         infra/tests ./unit/ and ./charts/, one go test per shard of their
#                 testdata/ci-shards.tsv as ci.yml runs them, without the tests that call
#                 dockertest.Require
#   infra-<package>-<shard>
#                 one of those shards alone (infra-unit-0, infra-charts-2), so that each shard
#                 runs in a job of its own
#   infra-docker  only the tests that call dockertest.Require, for a job with a Docker daemon
#                 (HEAVY_RUN_DOCKER=1 on an EC2 runner)
#   pkg, api      go test ./... of pkg and api
#
# CI is set, as in CI: a test that skips outside CI fails here instead.
#
# A test that cannot read the repository, find a tool CI has or reach a Docker daemon fails the
# same way on the head and on the base, and a package that outruns go test's timeout runs only
# part of its tests: a comparison of the two sides would show nothing. Such lines go to
# <suite>.blind, and the job exits 4 with a GATE-BLIND line. Otherwise it exits 0, whatever the
# tests did: gate-verdict.sh compares the sides. gate.done marks a job that ran to the end.
set -uo pipefail
root=${GATE_ROOT:-/work}
cd "$root" || exit 2
export CI=true GOWORK=off
blind_lines='could not locate repo root|not a git repository|is no commit of|dubious ownership|executable file not found|needs [a-z0-9-]+ on PATH|Cannot connect to the Docker daemon|panic: test timed out|^GATE-BLIND: '

git rev-parse --show-toplevel > /dev/null 2>&1 || { echo "GATE-BLIND: $root has no .git; start the job with HEAVY_RUN_GIT=1"; exit 4; }

# The tests of a package directory that call dockertest.Require(t) in their own body, as a -run
# pattern, empty when there are none: dockertest.Declared reads them from the package's syntax,
# and dockertest.Check keeps every test that runs docker among them. A base older than the list
# command has no declared test, so its Docker tests run where there is no daemon and fail there
# alone: base-only failures, which the verdict does not count.
docker_tests() {
  [ -d internal/dockertest/list ] || return 0
  go run ./internal/dockertest/list "./$1" || { echo "GATE-BLIND: the Docker tests of $1 cannot be listed" >&2; return 2; }
}

# infra [<package> <shard>]: every shard of unit and charts, or that one shard.
infra() {
  local pkg shard tests docker r=0 pkgs=${1:-unit charts} only=${2:-}
  cd infra/tests || return 2
  export LOOP_RUNTIME_CHART_CACHE=$root/.chart-cache
  for pkg in $pkgs; do
    docker=$(docker_tests "$pkg") || return 2
    while read -r shard; do
      [ -z "$only" ] || [ "$shard" = "$only" ] || continue
      tests=$(bash ../../.github/scripts/package_shard.sh tests "$pkg/testdata/ci-shards.tsv" "$shard") || return 2
      echo "=== shard $pkg $shard"
      go test -count=1 -v -run "$tests" ${docker:+-skip "$docker"} "./$pkg/" < /dev/null || { r=1; echo "--- FAIL: shard $pkg $shard"; }
    done < <(awk -F '\t' '!/^#/ { print $1 }' "$pkg/testdata/ci-shards.tsv" | sort -u)
  done
  return $r
}

infra_docker() {
  local pkg docker r=0
  cd infra/tests || return 2
  for pkg in unit charts; do
    docker=$(docker_tests "$pkg") || return 2
    [ -n "$docker" ] || continue
    echo "=== docker $pkg $docker"
    go test -count=1 -v -run "$docker" "./$pkg/" || { r=1; echo "--- FAIL: docker $pkg"; }
  done
  return $r
}

rc=0
rm -f "$root/gate.done"
for s in ${GATE_SUITES:-infra pkg api}; do
  case $s in
    infra) (infra) > "$root/$s.log" 2>&1 ;;
    infra-docker) (infra_docker) > "$root/$s.log" 2>&1 ;;
    infra-unit-[0-9]* | infra-charts-[0-9]*)
      part=${s#infra-}
      (infra "${part%-*}" "${part##*-}") > "$root/$s.log" 2>&1 ;;
    pkg) (cd pkg && go test -count=1 ./...) > "$root/$s.log" 2>&1 ;;
    api) (cd api && go test -count=1 ./...) > "$root/$s.log" 2>&1 ;;
    *) echo "gate-job.sh: unknown suite $s" >&2; exit 2 ;;
  esac
  echo "$s rc=$?"
  grep -E '^(--- FAIL|FAIL\s)' "$root/$s.log" | sed 's/ (.*//; s/\t[0-9.]*s$//' | sort -u > "$root/$s.fails"
  if grep -E "$blind_lines" "$root/$s.log" > "$root/$s.blind"; then
    echo "GATE-BLIND: $s has $(wc -l < "$root/$s.blind") lines of tests that cannot read the repository, find a tool, reach Docker or finish in time (see $s.blind)"
    rc=4
  fi
done
echo "rc=$rc" > "$root/gate.done"
echo GATE-DONE
exit $rc
