#!/usr/bin/env bash
# Model checks of the source archive objects (#1072): publishes, the collector,
# the reconciler, a two-step team deletion and build submissions, with PUT and
# DELETE requests that land after their database connection was lost.
#
# The protocol must pass. Each model with one guard removed must fail on the
# property that guard protects. A run counts only when TLC's exit code, the
# class of the result and the property name all match; an evaluation error, a
# crash, running out of memory or a timeout is a failure whatever the log says.
#
# Usage: formal/sources/check.sh quick|deep
#   quick: the mutants and the protocol with two references and two attempts
#          (sources-quick.cfg), under a minute; CI runs it.
#   deep:  the protocol with two references and three attempts (sources.cfg),
#          reduced by the symmetry of attempts and references. It explored
#          37,193,308 distinct states in about 40 minutes with four workers,
#          so it runs by hand on a dedicated host, never in a workflow.
#
# FORMAL_LIST_CHECKS=true runs nothing and prints "sources <check> SourceObjects" for each
# check of the profile (.github/scripts/formal_group_inputs.py keys the group on them).
# FORMAL_WORKERS sets TLC's worker count (default: one per processor).
# FORMAL_LOG_DIR keeps every TLC log (default: a temporary directory). TLC is
# the jar in formal/tools, checked against its SHA-256 (see formal/tools/NOTICE).
set -euo pipefail

profile=${1:-}
case "$profile" in
  quick | deep) ;;
  *)
    echo "usage: $0 quick|deep" >&2
    exit 2
    ;;
esac

# The jar and hash of formal/delivery/check.sh; formal/tools/NOTICE has its origin.
TLA_VERSION=v1.8.0
TLA_SHA256=b6cd3c359d6b9f5ee8af6699fb8e0e87606cbbff644954fbe79fd8f4b68da6f7

# TLC exit codes (tlc2.output.EC.ExitStatus in v1.8.0).
EXIT_PASS=0
EXIT_INVARIANT=12

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
logs=${FORMAL_LOG_DIR:-$work/logs}
mkdir -p "$logs"
trap 'rm -rf "$work"' EXIT

jar="$here/../tools/tla2tools.jar"
echo "${TLA_SHA256}  ${jar}" | sha256sum --check --quiet

list_checks=${FORMAL_LIST_CHECKS:-false}
if [ "$list_checks" != true ]; then
  java -version 2>&1 | head -1
  echo "TLC ${TLA_VERSION}, $(nproc) processors"
fi

failures=0

# check <config> <expected> <minutes>, where expected is "pass" or
# "invariant:<Name>".
check() {
  local config=$1 expected=$2 minutes=$3
  if [ "$list_checks" = true ]; then
    echo "sources $config SourceObjects"
    return
  fi
  local log="$logs/${config}.log" status=0 started=$SECONDS
  # A check that must pass checks its temporal properties once, on the complete state graph
  # (-lncheck final): the same check as TLC's default, which also stops every worker each time
  # the graph doubles to check what it has so far. Those stops took 214 s of the 762 s of
  # status-version-liveness on run 52560377895. A check that must find a violation keeps the
  # default, where they find it before the graph is complete.
  local lncheck=()
  [ "$expected" = pass ] && lncheck=(-lncheck final)
  (cd "$here" && timeout --kill-after=30 "${minutes}m" \
    java -XX:+UseParallelGC -cp "$jar" tlc2.TLC "${lncheck[@]}" \
    -workers "${FORMAL_WORKERS:-auto}" -noGenerateSpecTE -metadir "$work/${config}.states" \
    -config "${config}.cfg" SourceObjects.tla) > "$log" 2>&1 || status=$?
  local took=$((SECONDS - started))

  local ok=false
  case "$expected" in
    pass)
      [ "$status" -eq "$EXIT_PASS" ] && grep -q 'No error has been found' "$log" && ok=true ;;
    invariant:*)
      [ "$status" -eq "$EXIT_INVARIANT" ] &&
        grep -qE "^Error: Invariant ${expected#invariant:} is violated" "$log" && ok=true ;;
  esac

  if [ "$ok" = true ]; then
    if [ "$expected" = pass ]; then
      echo "ok    ${config} (${took}s): $(grep -E 'distinct states found' "$log" | tail -1)"
    else
      echo "ok    ${config} (${took}s): ${expected#*:} violated, as expected" \
        "($(grep -cE '^State [0-9]+:' "$log") states in the counterexample)"
    fi
    return
  fi

  echo "FAIL  ${config} (${took}s): expected ${expected}, TLC exited ${status}" \
    "(124 or 137 is the ${minutes} minute timeout); full log: ${log}"
  tail -n 200 "$log"
  failures=$((failures + 1))
}

if [ "$profile" = deep ]; then
  check sources pass 600
  exit "$failures"
fi

# One mutant per guard, then the protocol at the bounds CI checks.
check key-per-digest invariant:ReferenceIntact 10
check without-live-check invariant:QueuedNeverNamed 10
check without-orphan-recheck invariant:QueueOwnsQueued 10
check without-orphan-tenant-lock invariant:QueueOwnsQueued 10
check resolve-before-build invariant:WorkflowSourceIntact 10
check sources-quick pass 10

exit "$failures"
