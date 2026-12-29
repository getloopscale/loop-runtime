#!/usr/bin/env bash
# Model checks of the single execution of an agentic workflow stage (phase 6.1
# of #1062): the run record, the cell operator that owns the Job through the
# WorkflowRun, the Job controller, its pods and their nodes, the object store,
# the results service and the API's decisions (WorkflowRun.tla).
#
# The protocol must pass. Each model with one guard removed must fail on the
# property that guard protects. Where a guard is implied by others, the
# implication is an invariant of its own and the mutant turns off every layer
# of the chain (the comment of each configuration names them). A run counts
# only when TLC's exit code, the class of the result and the property name all
# match; an evaluation error, a crash, running out of memory or a timeout is a
# failure whatever the log says. Every log starts with the SHA-256 of the model
# and of the configuration it checked.
#
# Usage: formal/runs/check.sh quick|deep
#   quick: the mutants, then the protocol in parts: two producers and their
#          outputs (runs-outputs.cfg), outside deletions and a create sent twice
#          (runs-outside.cfg), a node cut off (runs-dark.cfg), a second attempt
#          (runs-retry.cfg) and liveness under fairness (runs-live-dark.cfg and,
#          without outputs, runs-live-outside-alone.cfg and, with a create sent
#          twice, runs-live-creates-outside.cfg); then the deadline clock
#          (RunDeadline.tla) and the requests, placement and commands around a
#          run (RunCommands.tla), each with its mutants. CI runs it, one job
#          per group (FORMAL_GROUP).
#   deep:  the parts too big for CI: a second attempt with outputs
#          (runs-retry-outputs.cfg), liveness with outputs and outside deletions
#          (runs-live-outside.cfg), liveness with outside deletions and a
#          node cut off at once (runs-live.cfg), liveness with a second attempt
#          (runs-live-retry.cfg) and for each pair and triple of the other
#          features but outputs and two pods with a third, which do not fit
#          (runs-live-<a>-<b>[-<c>].cfg, but runs-live-creates-outside, which
#          quick checks), and every feature
#          at once in simulation mode (runs-simulate*.cfg), by hand on a dedicated host,
#          never in a workflow. Everything at once has too many states for TLC;
#          induction.sh checks its safety properties with an inductive invariant.
#
# configs.py writes the configurations and the list of checks (runs-checks.txt);
# check.sh refuses to run when they differ from what configs.py writes.
#
# FORMAL_CONFIG runs only that configuration of the profile, so the deep checks can run on
# separate hosts at once; a name the profile does not list fails, with nothing checked.
# FORMAL_WORKERS sets TLC's worker count (default: one per processor).
# FORMAL_LOG_DIR keeps every TLC log (default: a temporary directory). TLC is the
# jar in formal/tools, checked against its SHA-256 (see formal/tools/NOTICE).
set -euo pipefail

profile=${1:-}
case "$profile" in
  quick | deep) ;;
  *)
    echo "usage: $0 quick|deep" >&2
    exit 2
    ;;
esac

# A deep check runs on a host of its own, so TLC takes most of its memory as heap. The JVM's
# default is a quarter: with it, runs-live-pods-retry ran out of a 2 GB heap during the
# liveness check (#1532).
heap=()
[ "$profile" = deep ] && heap=(-XX:MaxRAMPercentage=75)

# TLC is formal/tools/tla2tools.jar (origin, license and how to move to another TLC
# in formal/tools/NOTICE).
TLA_VERSION=v1.8.0
TLA_SHA256=b6cd3c359d6b9f5ee8af6699fb8e0e87606cbbff644954fbe79fd8f4b68da6f7

# A check whose expected result is "simulate:<N>" runs TLC's simulation mode: N random behaviors
# per worker, each up to SIMULATE_DEPTH steps, with every property of the configuration checked on
# each (a temporal property only on a behavior that closes a cycle). It is a signal, not a proof:
# a pass says no violation was met on those behaviors.
SIMULATE_DEPTH=1000

# TLC exit codes (tlc2.output.EC.ExitStatus in v1.8.0).
EXIT_PASS=0
EXIT_INVARIANT=12
EXIT_PROPERTY=13

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
logs=${FORMAL_LOG_DIR:-$work/logs}
mkdir -p "$logs"
trap 'rm -rf "$work"' EXIT

jar="$here/../tools/tla2tools.jar"
echo "${TLA_SHA256}  ${jar}" | sha256sum --check --quiet

group=${FORMAL_GROUP:-}
only=${FORMAL_CONFIG:-}
listing=${FORMAL_LIST_GROUPS:-false}
list_checks=${FORMAL_LIST_CHECKS:-false}
[ "$list_checks" != true ] || listing=true
if [ "$listing" != true ]; then
  java -version 2>&1 | head -1
  echo "TLC ${TLA_VERSION}, $(nproc) processors"
fi

failures=0

# TLC's fingerprint function and seed are fixed (-fp 1 -seed 1), so a check on one worker
# gives the same counterexample on every run.
# check <config> <expected> <minutes> [module] [workers] [trace], where expected is "pass",
# "invariant:<Name>", "property:<Name>" or "simulate:<behaviors per worker>", and module defaults
# to WorkflowRun.
check() {
  local config=$1 expected=$2 minutes=$3 module=${4:-WorkflowRun} workers=${5:-auto} trace=${6:--}
  [ "$workers" = auto ] && workers=${FORMAL_WORKERS:-auto}
  local log="$logs/${config}.log" status=0 started=$SECONDS mode=()
  case "$expected" in simulate:*) mode=(-simulate "num=${expected#simulate:}" -depth "$SIMULATE_DEPTH") ;; esac
  # A check that must pass checks its temporal properties once, on the complete state graph
  # (-lncheck final): the same check as TLC's default, which also stops every worker each time
  # the graph doubles to check what it has so far. Those stops took 214 s of the 762 s of
  # status-version-liveness on run 52560377895. A check that must find a violation keeps the
  # default, where they find it before the graph is complete.
  local lncheck=()
  [ "$expected" = pass ] && lncheck=(-lncheck final)
  (cd "$here" && sha256sum "${module}.tla" "${config}.cfg") > "$log"
  (cd "$here" && timeout --kill-after=30 "${minutes}m" \
    java -XX:+UseParallelGC "${heap[@]}" -cp "$jar" tlc2.TLC "${mode[@]}" "${lncheck[@]}" \
    -workers "$workers" -fp 1 -seed 1 -noGenerateSpecTE -metadir "$work/${config}.states" \
    -config "${config}.cfg" "${module}.tla") >> "$log" 2>&1 || status=$?
  local took=$((SECONDS - started)) why

  local ok=false
  case "$expected" in
    pass)
      [ "$status" -eq "$EXIT_PASS" ] && grep -q 'No error has been found' "$log" && ok=true ;;
    simulate:*)
      # Simulation prints no "No error" line: a pass is exit 0, the count of traces and no error.
      [ "$status" -eq "$EXIT_PASS" ] && grep -qE '[0-9]+ traces generated' "$log" &&
        ! grep -qE '^Error:' "$log" && ok=true ;;
    invariant:*)
      [ "$status" -eq "$EXIT_INVARIANT" ] &&
        grep -qE "^Error: Invariant ${expected#invariant:} is violated" "$log" && ok=true ;;
    property:*)
      [ "$status" -eq "$EXIT_PROPERTY" ] &&
        grep -qE "^Error: (Action|Temporal) property ${expected#property:} (is|was) violated" "$log" &&
        ok=true ;;
  esac

  if [ "$ok" = true ] && [ "$trace" != - ] && ! why=$("$here/trace-order.sh" "$log" "$trace"); then
    ok=false
    echo "FAIL  ${config}: ${why}"
  fi

  if [ "$ok" = true ]; then
    if [[ "$expected" == simulate:* ]]; then
      echo "ok    ${config} (${took}s): no violation in $(grep -oE '[0-9]+ traces generated \(trace length: mean=[0-9]+' "$log" | tail -1)), depth up to ${SIMULATE_DEPTH}"
    elif [ "$expected" = pass ]; then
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

# configs.py writes every configuration and runs-checks.txt; a configuration edited by hand,
# added or deleted fails here, before any model runs.
python3 "$here/configs.py" --check

# Each line of runs-checks.txt: scope, CI group, configuration, module, expected result,
# minutes, TLC workers ("auto" takes FORMAL_WORKERS), and the steps the counterexample must
# take in order ("-" for none; trace-order.sh). Quick runs the quick lines of FORMAL_GROUP (every group when it is empty); deep runs
# the deep lines. FORMAL_LIST_GROUPS=true runs nothing and prints the group of every quick line,
# for CI to compare with its jobs; FORMAL_LIST_CHECKS=true prints "<group> <config> <module>"
# instead (.github/scripts/formal_group_inputs.py keys each group on them). A group that
# selects no check fails the run.
ran=0
while read -r scope in config module expected minutes workers trace; do
  case "$scope" in
    '#'* | '') continue ;;
  esac
  [ "$scope" = "$profile" ] || continue
  if [ "$list_checks" = true ]; then
    echo "$in $config $module"
    continue
  elif [ "$listing" = true ]; then
    echo "$in"
    continue
  fi
  [ -z "$only" ] || [ "$only" = "$config" ] || continue
  if [ -z "$group" ] || [ "$group" = "$in" ]; then
    check "$config" "$expected" "$minutes" "$module" "$workers" "$trace"
    ran=$((ran + 1))
  fi
done < "$here/runs-checks.txt"

if [ "$listing" != true ] && [ "$ran" -eq 0 ]; then
  echo "FAIL  no ${profile} check in group '${group}' and configuration '${only}' (empty is any)"
  exit 1
fi
exit "$failures"
