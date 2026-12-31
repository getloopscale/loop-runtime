#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-dispatch.sh <name> <side> <image> <cache-dir> <read-cache> <env> <base> <part>...: runs on the ops
# host for heavy-gate.sh start. Each part of one side of a gate (infra-unit-0, pkg, ...) gets a
# heavy-run job of its own, <name>-<side>-<part>, on a copy of the tree heavy-gate.sh synced to
# <name>-<side>-src. The jobs queue at once, so they run side by side: in the free local slots
# first and on the EC2 runners when none is free, as heavy-run places any job.
#
# <cache-dir> is "-" or the base cache of this tree, develop tip, image and gate-job.sh. With
# <read-cache> 1, a part already there is read from it instead of run again; with 0 the part runs
# and gate-collect.sh keeps it there when it runs clean. <env> is "-" or extra heavy-run settings,
# such as HEAVY_RUN_DOCKER=1. <base> is the gate's base commit, which the ops part's tree is put
# on with its whole history (HEAVY_RUN_GIT_BASE, HEAVY_RUN_GIT_DEPTH=0), as CI's ops and secrets
# shards check out a pull request: their tests read commits and refuse a shallow history. It
# writes the side's manifest, <name>-<side>.gate, for gate-collect.sh.
#
# A part is one job, and the job runs the part's suites: operators runs build and operators,
# ops runs ops and secrets, any other part the suite of its name.
set -euo pipefail
[ $# -ge 8 ] || { echo "usage: gate-dispatch.sh <name> <side> <image> <cache-dir> <read-cache> <env> <base> <part>..." >&2; exit 2; }
name=$1 side=$2 image=$3 cache=$4 read_cache=$5 extra=$6 base=$7
shift 7
root=${HEAVY_GATE_ROOT:-/srv/test-runner}
src=$root/$name-$side-src
manifest=$root/$name-$side.gate
[ "$extra" != - ] || extra=""
# The floor in <env> is taken out of it and applied per part below, after the part's own.
asked='' rest=''
for word in $extra; do
  case $word in HEAVY_RUN_MIN_CPUS=*) asked=${word#HEAVY_RUN_MIN_CPUS=} ;; *) rest="$rest $word" ;; esac
done
extra=${rest# }
[ -z "$asked" ] || [[ $asked =~ ^[1-9][0-9]*$ ]] || { echo "gate-dispatch.sh: HEAVY_RUN_MIN_CPUS=$asked is not a whole number of CPUs" >&2; exit 2; }
[ -d "$src" ] || { echo "gate-dispatch.sh: $src is missing; heavy-gate.sh start syncs it first" >&2; exit 2; }

# The private modules the tree's go.sum files name (github.com/getloopscale, but loop-runtime's
# own, which the tree holds), copied from this host's module cache into the tree as a module
# proxy, which gate-job.sh reads: an EC2 runner has no GitHub credential and needs none. It goes
# under node_modules/, which .gitignore keeps out of the commit heavy-run makes of the tree, and
# gate-job.sh moves it out of the tree before any test runs. A module missing here stops the
# dispatch, naming it.
gomod=${HEAVY_GATE_GOMODCACHE:-$root/cache/gomod}
while read -r mod ver; do
  from=$gomod/cache/download/$mod/@v
  to=$src/node_modules/.gate-goproxy/$mod/@v
  mkdir -p "$to"
  if [ "${ver%/go.mod}" != "$ver" ]; then files="${ver%/go.mod}.mod"; else files="$ver.mod $ver.zip $ver.info"; fi
  for f in $files; do
    [ -f "$from/$f" ] || { echo "gate-dispatch.sh: $mod@${ver%/go.mod} is not in $gomod ($from/$f); a job on an EC2 runner could not load it" >&2; exit 3; }
    cp "$from/$f" "$to/$f"
  done
  echo "${ver%/go.mod}" >> "$to/list"
  sort -u -o "$to/list" "$to/list"
done < <(find "$src" -name go.sum -not -path '*/node_modules/*' -exec awk '$1 ~ /^github\.com\/getloopscale\// && $1 !~ /^github\.com\/getloopscale\/loop-runtime(\/|$)/ { print $1, $2 }' {} + | sort -u)

# A cache entry lives two days: by then the base it was for is long behind.
[ ! -d "$root/gate-cache" ] || find "$root/gate-cache" -mindepth 1 -maxdepth 1 -mmin +2880 -exec rm -rf {} +

: > "$manifest"
for part in "$@"; do
  job=$name-$side-$part
  git_env=HEAVY_RUN_GIT=1
  # The operators parts (the fast gate's affected-operators too) and the database shards take
  # no slot of fewer than 5 CPUs: on a 2 CPU slot
  # of the ops host their go tests passed timeouts a runner slot passes (2026-12-30), and the
  # verdict depended on the slot drawn. A heavy-run older than HEAVY_RUN_MIN_CPUS ignores it.
  # The floor heavy-gate.sh start was asked for (HEAVY_RUN_MIN_CPUS in <env>, #1996) raises every
  # part to it, and never lowers a part's own: the larger of the two wins.
  cpus=
  case $part in operators | affected-operators | api-db-* | mutants-*) cpus=5 ;; esac
  if [ -n "$asked" ] && { [ -z "$cpus" ] || [ "$asked" -gt "$cpus" ]; }; then cpus=$asked; fi
  floor=HEAVY_RUN_MIN_CPUS=$cpus
  case $part in
    operators) suites="build operators mutants" ;;
    ops) suites="ops secrets" git_env="HEAVY_RUN_GIT=1 HEAVY_RUN_GIT_DEPTH=0 HEAVY_RUN_GIT_BASE=$base" ;;
    *) suites=$part ;;
  esac
  keep=-
  if [ "$cache" != - ]; then
    keep=$cache/$part
    if [ "$read_cache" = 1 ] && [ -f "$keep/gate.done" ]; then
      echo "gate-dispatch.sh: $job read from the base cache ($keep)"
      echo "$part $keep - - ${suites// /,}" >> "$manifest"
      continue
    fi
  fi
  [ ! -e "$root/$job" ] || heavy-run clean "$job"
  cp -a "$src" "$root/$job"
  # shellcheck disable=SC2086 # $git_env, $floor and $extra are lists of VAR=value words
  nohup env $git_env $floor $extra heavy-run "$job" "$image" env GATE_SUITES="$suites" GATE_BASE="$base" \
    bash /work/infra/tools/heavy-gate/gate-job.sh > "/tmp/$job.out" 2>&1 < /dev/null &
  echo "$part $root/$job /tmp/$job.out $keep ${suites// /,}" >> "$manifest"
done
rm -rf "$src"
