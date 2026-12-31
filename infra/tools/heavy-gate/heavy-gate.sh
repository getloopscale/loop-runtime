#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# heavy-gate.sh: gate a loop-runtime head against a base on the heavy-run queue of the ops host.
#
#   heavy-gate.sh start <name> <repo> <head> <base>            the fast gate, the default
#   heavy-gate.sh start --full <name> <repo> <head> <base> [parts]
#                                                              parts: "infra pkg api operators ops" (default)
#   heavy-gate.sh result <name>                                VERDICT GREEN exits 0, RED 1
#   heavy-gate.sh clean <name>
#   heavy-gate.sh parts <name> <repo> <sha> [parts]           the jobs start gives that side
#   heavy-gate.sh changed <name> <repo> <base> <sha>           the files a side changes
#
# The fast gate (start without --full) runs the head alone, with the parts affected_packages.py
# fast plans from the files the head changes against the base: build and ops always, the infra
# suites when a path they read changes, the tests of the changed packages and their importers in
# each module (affected-<module>), and the tenant-isolation suite without its mutants (api-db-0)
# when the head reaches it. It runs no mutants, no TLC and no base side: the merge queue and the
# nightly run do. Its verdict is gate-verdict.sh --head-only: any failure is RED.
#
# --full: start syncs both trees (git archive) to the ops host, and gate-dispatch.sh gives each part of
# each side a heavy-run job of its own, <name>-<side>-<part>, with HEAVY_RUN_GIT=1: heavy-run makes
# each tree a commit on develop's tip, as CI's merge commit of a pull request is, so the tests that
# read the repository work. The parts are infra-unit and infra-charts, which run the shards of
# infra/tests/{unit,charts}/testdata/ci-shards.tsv at once inside the job, infra-helm and
# infra-other, the rest of ci.yml's infra shard in infra/tests, then pkg and api. All
# of them queue at once and run side by side, in the free local slots and on the EC2 runners.
# On the head, with HEAVY_RUN_DOCKER=1: infra's Docker tests (infra-docker) and, with api, ci.yml's
# tenant-isolation job against PostgreSQL and Gitea (api-db).
#
# The base cache: a part that ran clean is kept on the ops host under the tree's SHA, develop's
# tip, the job image and gate-job.sh, and a base part found there is not run again. Every agent
# gates against the same workspace, so the base is mostly read from there. The head always runs.
#
# start also runs ci.yml's changelog-fragments check (gate-changelog.sh) where it runs, without a
# slot. result runs gate-collect.sh on each side, then gate-verdict.sh, once every job has ended,
# and is RED when the changelog check did not pass. Each round that reaches a verdict is appended
# once to /srv/test-runner/gate-ledger.tsv on the host (gate-record.sh); clean leaves the ledger.
# HEAVY_GATE_HOST names the host (loopscale-ops), HEAVY_GATE_IMAGE the job image (go).
# HEAVY_RUN_MIN_CPUS, when set, is the fewest CPUs any job of the gate runs on, on every side.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
host=${HEAVY_GATE_HOST:-loopscale-ops}
image=${HEAVY_GATE_IMAGE:-go}
usage() { sed -n '7,13p' "$0" >&2; exit 2; }
[ $# -ge 2 ] || usage
cmd=$1
mode=fast
if [ "$cmd" = start ] && [ "$2" = --full ]; then
  mode=full
  shift
fi
name=$2
[[ $name =~ ^[a-z0-9][a-z0-9-]*$ ]] || { echo "heavy-gate.sh: name '$name' is not lower case letters, digits and dashes" >&2; exit 2; }

# HEAVY_GATE_ROOT: the directory on the host the jobs, their records and the ledger live in.
root=${HEAVY_GATE_ROOT:-/srv/test-runner}

# parts <repo> <sha> <suites>: the jobs of one side. infra is four jobs: infra-unit and
# infra-charts, each running its package's shards at once (a tree without the shard files of CI,
# testdata/ci-shards.tsv, runs the two in one job, infra), and infra-helm and infra-other, the
# other go test lines ci.yml's infra shard runs in infra/tests (#1973).
parts() {
  local repo=$1 sha=$2 suite pkg
  for suite in $3; do
    if [ "$suite" != infra ]; then echo "$suite"; continue; fi
    if git -C "$repo" cat-file -e "$sha:infra/tests/unit/testdata/ci-shards.tsv" 2> /dev/null &&
      git -C "$repo" cat-file -e "$sha:infra/tests/charts/testdata/ci-shards.tsv" 2> /dev/null; then
      for pkg in unit charts; do echo "infra-$pkg"; done
    else
      echo infra
    fi
    echo infra-helm
    echo infra-other
  done
}

# changed <repo> <base> <sha>: the files sha changes against base, which the mutants suite reads
# (gate-job.sh, #1976). The base against itself changes none.
changed() {
  git -C "$1" diff --name-only "$2" "$3" --
}

# mutant_parts <tree>: the jobs for the mutants the head's changes reach (gate-mutants.sh plan,
# #1976), mutants-1 to mutants-<n>, written with their package and shard to the tree's
# node_modules/.gate-mutant-parts, which gate-job.sh reads, and printed.
mutant_parts() {
  local plan n=0 pkg shard
  plan=$(GOWORK=off bash "$here/gate-mutants.sh" plan "$1") || { echo "heavy-gate.sh: cannot plan the mutants the head reaches" >&2; return 3; }
  : > "$1/node_modules/.gate-mutant-parts"
  while read -r pkg shard; do
    [ -n "$pkg" ] || continue
    n=$((n + 1))
    echo "mutants-$n $pkg $shard" >> "$1/node_modules/.gate-mutant-parts"
    echo "mutants-$n"
  done <<< "$plan"
}

# tree <sha> <repo>: a directory with the archive of sha, this checkout's job scripts and the
# files sha changes against the base, for side.
tree() {
  local sha=$1 repo=$2 dir
  dir=$(mktemp -d)
  git -C "$repo" archive "$sha" | tar -x -C "$dir"
  # The jobs run this checkout's gate-job.sh and gate-mutants.sh, which a base older than it may
  # not have. On the head they are the same files; on the base they can only add base-only
  # failures, and the verdict reads the head-only ones.
  mkdir -p "$dir/infra/tools/heavy-gate"
  cp "$here/gate-job.sh" "$here/gate-mutants.sh" "$dir/infra/tools/heavy-gate/"
  mkdir -p "$dir/node_modules"
  changed "$repo" "$base" "$sha" > "$dir/node_modules/.gate-changed-files"
  echo "$dir"
}

# fast_parts <tree>: the parts of the fast gate's head, from affected_packages.py fast run on the
# tree in CI's Go workspace (go.work with the contracts module at the version api/go.mod
# requires, as gate-job.sh builds it). The affected-<module> rows go to the tree's
# node_modules/.gate-affected-parts, which gate-job.sh reads. It prints "head <part>" and
# "docker <part>" lines, and the plan's reasons on stderr.
fast_parts() {
  local dir=$1 work plan line part contracts version cdir
  work=$(mktemp -d)
  if [ -f "$dir/go.work" ]; then
    contracts=github.com/getloopscale/contracts
    sed -E "s#(^|[[:space:]])\./#\1$dir/#g" "$dir/go.work" > "$work/go.work"
    if grep -q 'loop-runtime-contracts' "$work/go.work"; then
      version=$(awk -v m="$contracts" '$1 == m { print $2; exit } $1 == "require" && $2 == m { print $3; exit }' "$dir/api/go.mod")
      cdir=$(cd "$dir/api" && GOWORK=off go mod download -json "$contracts@$version" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$/\1/p')
      [ -n "$cdir" ] && [ -d "$cdir" ] || { echo "heavy-gate.sh: cannot download $contracts@$version to plan the fast gate" >&2; return 3; }
      sed -i -E "s#\.\./loop-runtime-contracts#$cdir#" "$work/go.work"
    fi
  else
    echo "heavy-gate.sh: the head has no go.work; the fast gate plans in CI's Go workspace" >&2
    return 3
  fi
  plan=$(cd "$dir" && GOWORK=$work/go.work python3 -I "$here/../../../.github/scripts/affected_packages.py" fast "$dir/node_modules/.gate-changed-files") ||
    { echo "heavy-gate.sh: affected_packages.py cannot plan the fast gate" >&2; return 3; }
  rm -rf "$work"
  : > "$dir/node_modules/.gate-affected-parts"
  while read -r line; do
    part=${line%% *}
    case $part in
      '#'*) echo "heavy-gate.sh: ${line#\# }" >&2 ;;
      build | ops) echo "head $part" ;;
      infra)
        # The head's own infra parts, as --full gives them, and their Docker tests.
        parts "$repo" "$head" infra | sed 's/^/head /'
        echo "docker infra-docker" ;;
      api-db) echo "docker api-db-0" ;;
      affected-*)
        echo "$line" >> "$dir/node_modules/.gate-affected-parts"
        echo "head $part" ;;
      *) echo "heavy-gate.sh: the fast plan names a part it does not know: $line" >&2; return 3 ;;
    esac
  done <<< "$plan"
}

# side <side> <tree> <repo> <cache-dir> <read-cache> <env> <part>...
side() {
  local side=$1 dir=$2 repo=$3 cache=$4 read_cache=$5 extra=$6 more
  shift 6
  # The head's operators part names the mutants the head reaches; each runs in a job of its own.
  if [ "$side" = head ] && [[ " $* " == *" operators "* ]]; then
    more=$(mutant_parts "$dir") || exit 3
    # shellcheck disable=SC2086 # part names, mutants-<n>, one word each
    set -- "$@" $more
    echo "heavy-gate.sh: the head reaches the mutants of $(wc -l < "$dir/node_modules/.gate-mutant-parts") jobs (node_modules/.gate-mutant-parts)"
  fi
  rsync -a --delete "$dir/" "$host:$root/$name-$side-src/"
  rm -rf "$dir"
  # ssh joins its arguments into one command line that the remote shell splits again: each is
  # quoted, so settings with a space ("HEAVY_RUN_DOCKER=1 HEAVY_RUN_MIN_CPUS=5") arrive as one.
  # shellcheck disable=SC2029
  ssh "$host" "bash -s -- $(printf '%q ' "$name" "$side" "$image" "$cache" "$read_cache" "$extra" "$base" "$@")" < "$here/gate-dispatch.sh"
}

# sides: the sides <name> has on the host.
sides() {
  # shellcheck disable=SC2029
  ssh "$host" "cd $root && for s in head base docker; do [ ! -f $name-\$s.gate ] || echo \$s; done"
}

case $cmd in
changed)
  [ $# -ge 5 ] || usage
  changed "$3" "$4" "$5" ;;
parts)
  [ $# -ge 4 ] || usage
  parts "$3" "$(git -C "$3" rev-parse --verify "$4^{commit}")" "${5:-infra pkg api operators ops}" ;;
start)
  [ $# -ge 5 ] || usage
  if [ "$mode" = fast ] && [ $# -gt 5 ]; then
    echo "heavy-gate.sh: the fast gate plans its own parts; a list of parts needs start --full" >&2
    exit 2
  fi
  repo=$3 suites=${6:-infra pkg api operators ops}
  head=$(git -C "$repo" rev-parse --verify "$4^{commit}") base=$(git -C "$repo" rev-parse --verify "$5^{commit}")
  # HEAVY_RUN_MIN_CPUS: the fewest CPUs any job of the gate may run on, for every side (#1996). On
  # a loaded ops host a part that draws a 2 or 3 CPU local slot can run out of time where a runner
  # slot passes; 5 sends every job to a runner. A part's own floor is never lowered by it.
  floor=-
  if [ -n "${HEAVY_RUN_MIN_CPUS:-}" ]; then
    [[ $HEAVY_RUN_MIN_CPUS =~ ^[1-9][0-9]*$ ]] ||
      { echo "heavy-gate.sh: HEAVY_RUN_MIN_CPUS=$HEAVY_RUN_MIN_CPUS is not a whole number of CPUs" >&2; exit 2; }
    floor=HEAVY_RUN_MIN_CPUS=$HEAVY_RUN_MIN_CPUS
  fi
  # The cache key: the develop tip heavy-run puts each tree on, the image the jobs run and the
  # gate-job.sh they run, beside the tree's SHA.
  develop=$(git -C "$repo" ls-remote origin refs/heads/develop | cut -f 1)
  [[ $develop =~ ^[0-9a-f]{40}$ ]] || { echo "heavy-gate.sh: cannot read develop's tip from origin" >&2; exit 3; }
  # shellcheck disable=SC2029
  ref=$(ssh "$host" "awk -v i='$image' '\$1 == i { print \$2 }' /etc/heavy-run/job-images")
  key=$( { echo "${ref:-$image}"; cat "$here/gate-job.sh"; } | sha256sum | cut -c 1-12)
  cache() { echo "$root/gate-cache/$1-$develop-$key"; }
  # ci.yml's changelog-fragments check, here, without a slot; result reads what it said.
  changelog_rc=0
  changelog=$(bash "$here/gate-changelog.sh" "$repo" "$head" "$base" 2>&1) || changelog_rc=$?
  # shellcheck disable=SC2029
  printf 'rc=%s\n%s\n' "$changelog_rc" "$changelog" | ssh "$host" "cat > $root/$name.changelog"
  # shellcheck disable=SC2029
  ssh "$host" "echo $mode > $root/$name.mode"
  # When the round started, fast or full, for the ledger result appends to (gate-record.sh).
  # shellcheck disable=SC2029
  ssh "$host" "echo \$(date +%s) $head $base $suites > $root/$name.started && rm -f $root/$name.recorded $root/$name.verdict"
  if [ "$mode" = fast ]; then
    dir=$(tree "$head" "$repo")
    planned=$(fast_parts "$dir") || exit 3
    mapfile -t head_parts < <(awk '$1 == "head" { print $2 }' <<< "$planned")
    mapfile -t docker_parts < <(awk '$1 == "docker" { print $2 }' <<< "$planned")
    side head "$dir" "$repo" - 0 "$floor" "${head_parts[@]}"
    docker_env=HEAVY_RUN_DOCKER=1
    [ "$floor" = - ] || docker_env="$docker_env $floor"
    [ ${#docker_parts[@]} = 0 ] || side docker "$(tree "$head" "$repo")" "$repo" - 0 "$docker_env" "${docker_parts[@]}"
    echo "heavy-gate.sh: started the fast gate $name: head $head, parts: ${head_parts[*]}; Docker job: ${docker_parts[*]:-none}; no base side"
    exit 0
  fi
  # Whether CI passed the base, for gate-verdict.sh: asked now, so that result reads what start saw.
  base_ci=$(bash "$here/gate-base-ci.sh" "$base")
  # shellcheck disable=SC2029
  ssh "$host" "echo $base_ci > $root/$name.base-ci"
  mapfile -t head_parts < <(parts "$repo" "$head" "$suites")
  mapfile -t base_parts < <(parts "$repo" "$base" "$suites")
  side head "$(tree "$head" "$repo")" "$repo" "$(cache "$head")" 0 "$floor" "${head_parts[@]}"
  side base "$(tree "$base" "$repo")" "$repo" "$(cache "$base")" 1 "$floor" "${base_parts[@]}"
  docker_parts=()
  case " $suites " in *" infra "*) docker_parts+=(infra-docker) ;; esac
  case " $suites " in *" api "*) docker_parts+=(api-db-0 api-db-1 api-db-2 api-db-3 api-db-4) ;; esac
  docker_env=HEAVY_RUN_DOCKER=1
  [ "$floor" = - ] || docker_env="$docker_env $floor"
  [ ${#docker_parts[@]} = 0 ] || side docker "$(tree "$head" "$repo")" "$repo" - 0 "$docker_env" "${docker_parts[@]}"
  echo "heavy-gate.sh: started $name: head $head, ${#head_parts[@]} parts; base $base, ${#base_parts[@]} parts; Docker job: ${docker_parts[*]:-none}" ;;
result)
  dirs=()
  for s in $(sides); do
    ssh "$host" bash -s -- "$root/$name-$s.gate" "$root/$name-$s" < "$here/gate-collect.sh"
    dirs+=("$root/$name-$s")
  done
  # shellcheck disable=SC2029
  started=$(ssh "$host" "cat $root/$name.mode 2> /dev/null || echo full")
  verdict_rc=0
  if [ "$started" = fast ]; then
    [ ${#dirs[@]} -ge 1 ] || { echo "heavy-gate.sh: $name has no head on $host" >&2; exit 2; }
    # shellcheck disable=SC2029
    verdict=$(ssh "$host" "bash -s -- --head-only ${dirs[*]}" < "$here/gate-verdict.sh") || verdict_rc=$?
  else
    [ ${#dirs[@]} -ge 2 ] || { echo "heavy-gate.sh: $name has no head and base on $host" >&2; exit 2; }
    # shellcheck disable=SC2029
    base_ci=$(ssh "$host" "cat $root/$name.base-ci") || { echo "heavy-gate.sh: $name has no record of its base's CI" >&2; exit 2; }
    # shellcheck disable=SC2029
    verdict=$(ssh "$host" "GATE_BASE_CI=$base_ci bash -s -- ${dirs[*]}" < "$here/gate-verdict.sh") || verdict_rc=$?
  fi
  # shellcheck disable=SC2029
  changelog=$(ssh "$host" "cat $root/$name.changelog") || changelog="rc=missing"
  if [ "${changelog%%$'\n'*}" != rc=0 ]; then
    verdict=$(printf '%s\n%s\n%s\n%s' "$verdict" "RED: the changelog fragments check did not pass (ci.yml, changelog-fragments):" "$changelog" "VERDICT RED")
    verdict_rc=1
  fi
  echo "$verdict"
  # Every round that reached a verdict goes to the ledger on the host, once (gate-record.sh).
  # shellcheck disable=SC2029
  printf '%s\n' "$verdict" | ssh "$host" "cat > $root/$name.verdict"
  # shellcheck disable=SC2029
  ssh "$host" "bash -s -- $root $name $verdict_rc" < "$here/gate-record.sh" >&2
  exit "$verdict_rc" ;;
clean)
  # shellcheck disable=SC2029
  ssh "$host" "cd $root && for s in head base docker; do
      [ ! -f $name-\$s.gate ] || while read -r part dir out keep; do
        [ \"\$out\" = - ] || { heavy-run clean $name-\$s-\$part; rm -f \"\$out\"; }
      done < $name-\$s.gate
      rm -rf $name-\$s $name-\$s-src $name-\$s.gate
    done
    rm -f $name.changelog $name.base-ci $name.started $name.verdict $name.recorded $name.mode" ;;
*) usage ;;
esac
