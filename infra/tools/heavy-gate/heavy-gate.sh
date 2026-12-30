#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# heavy-gate.sh: gate a loop-runtime head against a base on the heavy-run queue of the ops host.
#
#   heavy-gate.sh start <name> <repo> <head> <base> [suites]   suites: "infra pkg api" (default)
#   heavy-gate.sh result <name>                                VERDICT GREEN exits 0, RED 1
#   heavy-gate.sh clean <name>
#
# start syncs both trees (git archive) to the ops host and runs gate-job.sh on each in its own
# job, <name>-head and <name>-base, with HEAVY_RUN_GIT=1: heavy-run makes each tree a commit on
# develop's tip, as CI's merge commit of a pull request is, so the tests that read the repository
# work. With infra, a third job, <name>-docker, runs the head's Docker tests with
# HEAVY_RUN_DOCKER=1 on an EC2 runner. result runs gate-verdict.sh there once all have ended.
# HEAVY_GATE_HOST names the host (loopscale-ops), HEAVY_GATE_IMAGE the job image (go).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
host=${HEAVY_GATE_HOST:-loopscale-ops}
image=${HEAVY_GATE_IMAGE:-go}
usage() { sed -n '7,9p' "$0" >&2; exit 2; }
[ $# -ge 2 ] || usage
cmd=$1 name=$2
[[ $name =~ ^[a-z0-9][a-z0-9-]*$ ]] || { echo "heavy-gate.sh: name '$name' is not lower case letters, digits and dashes" >&2; exit 2; }

job() { # job <side> <sha> <repo> <suites> [env...]
  local side=$1 sha=$2 repo=$3 suites=$4 dir
  shift 4
  dir=$(mktemp -d)
  git -C "$repo" archive "$sha" | tar -x -C "$dir"
  # The job runs this checkout's gate-job.sh, which a base older than it does not have. On the
  # head it is the same file; on the base it is one file more, which can only add base-only
  # failures, and the verdict reads the head-only ones.
  mkdir -p "$dir/infra/tools/heavy-gate"
  cp "$here/gate-job.sh" "$dir/infra/tools/heavy-gate/gate-job.sh"
  rsync -a --delete "$dir/" "$host:/srv/test-runner/$name-$side/"
  rm -rf "$dir"
  # shellcheck disable=SC2029 # expanded here on purpose: the values are this script's
  ssh "$host" "nohup env HEAVY_RUN_GIT=1 $* heavy-run $name-$side $image env GATE_SUITES='$suites' bash /work/infra/tools/heavy-gate/gate-job.sh > /tmp/$name-$side.out 2>&1 < /dev/null &"
}

case $cmd in
start)
  [ $# -ge 5 ] || usage
  repo=$3 suites=${6:-infra pkg api}
  head=$(git -C "$repo" rev-parse --verify "$4^{commit}") base=$(git -C "$repo" rev-parse --verify "$5^{commit}")
  job head "$head" "$repo" "$suites" HEAVY_RUN_PLACEMENT=local
  job base "$base" "$repo" "$suites" HEAVY_RUN_PLACEMENT=local
  case " $suites " in *" infra "*) job docker "$head" "$repo" infra-docker HEAVY_RUN_DOCKER=1 ;; esac
  echo "heavy-gate.sh: started $name-head ($head) and $name-base ($base)$(case " $suites " in *" infra "*) echo " and $name-docker" ;; esac)" ;;
result)
  # shellcheck disable=SC2029
  ssh "$host" "for side in head base docker; do f=/tmp/$name-\$side.out; [ -e \$f ] || continue
      grep -q \"^heavy-run: $name-\$side exited\" \$f || { echo \"heavy-gate.sh: $name-\$side has not ended\"; exit 3; }; done"
  docker=""
  # shellcheck disable=SC2029
  if ssh "$host" "[ -d /srv/test-runner/$name-docker ]"; then docker=/srv/test-runner/$name-docker; fi
  ssh "$host" bash -s -- "/srv/test-runner/$name-head" "/srv/test-runner/$name-base" ${docker:+"$docker"} < "$here/gate-verdict.sh" ;;
clean)
  # shellcheck disable=SC2029
  ssh "$host" "for side in head base docker; do [ ! -d /srv/test-runner/$name-\$side ] || heavy-run clean $name-\$side; rm -f /tmp/$name-\$side.out; done" ;;
*) usage ;;
esac
