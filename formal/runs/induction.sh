#!/usr/bin/env bash
# Checks with Apalache that IndInv of WorkflowRunInduction.tla is an inductive
# invariant of WorkflowRun.tla, for the constants of the deep profile (two pods,
# two attempts, two creates in flight, outputs, a node cut off, outside
# deletions and late reports, all at once), so the safety properties of the
# model hold in every reachable state at any depth for those constants. TLC
# cannot finish that configuration: it has too many states (#1532).
#
# Each check is one Apalache run over every state IndInv allows, reachable or
# not:
#   init:   Init => IndInv
#   step:   IndInv /\ Next => IndInv'
#   action: IndInv /\ Next => ActionSafety, the action properties of the two
#           configurations as predicates over one step
# IndInv contains the safety properties, so IndInv => Safety needs no check.
#
# The protocol must pass all three. Each safety mutant of configs.py, its
# guards off, must break the induction: step or action finds a state. Each
# lemma has a mutant of its own that breaks it (configs.py, LEMMA_BREAKERS):
#   lemma:  IndInv /\ Next => Lemma', which must find a state under that mutant.
# And each lemma is needed: with the protocol's constants, IndInv without it is
# not inductive (needed: the step check of IndInvWithout<Lemma> finds a state).
# A consequence of IndInv that another check rests on (configs.py,
# INDUCTION_IMPLIED) must hold in every state IndInv allows (implied: IndInv
# => Name, with no step).
# A run counts only when Apalache's exit code and its outcome line agree; a type
# error, a crash or a timeout is a failure.
#
# Usage: formal/runs/induction.sh quick
#   FORMAL_GROUP names the group of induction-checks.txt to run: runs-induction
#   (the protocol and the checks of each lemma) or one third of the mutants;
#   empty runs every group. FORMAL_LIST_GROUPS=true prints the groups and runs
#   nothing; FORMAL_LIST_CHECKS=true prints "<group> - MCWorkflowRunInduction" for each check
#   instead (.github/scripts/formal_group_inputs.py keys each group on them). FORMAL_LOG_DIR keeps every log (default: a temporary directory).
#
# Apalache 0.63.0 is copied out of its official image, named by digest: the
# digest names the bytes, so they cannot change under it, as the release asset
# of tlaplus v1.8.0 did on 2026-12-24. The release archive is not used: its
# GitHub release is mutable, and at 192 MB it is too large for formal/tools.
# APALACHE_HOME names a directory with the same files, for a host without
# docker (copy /opt/apalache out of the image once). Either way the launcher and
# the jar are checked against the SHA-256 below before a check runs. The jar of
# the image differs from the jar of the release archive in one class,
# apalache/BuildInfo$.class (the build time); the other 31135 entries match.
set -euo pipefail

[ "${1:-}" = quick ] || { echo "usage: $0 quick" >&2; exit 2; }

APALACHE_VERSION=0.63.0
APALACHE_IMAGE=ghcr.io/apalache-mc/apalache@sha256:9ae9b33e01a36c610f2caabc48c10794ad295b0feedebf60dc9f366e1c573199
APALACHE_FILES_SHA256='f8d4643705369d0642d9345a479e7cc8b7929710dc966e7f9a374bf03e526fe4  bin/apalache-mc
5474868102ae03475ecd1ecba8f85924a8ce752d2477d2443bb01136641dbd1f  lib/apalache.jar'

# Apalache exit codes (apalache-mc --help, "exit codes"): 0 no error, 12 a
# counterexample.
EXIT_PASS=0
EXIT_VIOLATION=12

here=$(cd "$(dirname "$0")" && pwd)
groups=$(awk '!/^#/ && NF { print $1 }' "$here/induction-checks.txt" | sort -u)
if [ "${FORMAL_LIST_CHECKS:-false}" = true ]; then
  awk '!/^#/ && NF { print $1 " - MCWorkflowRunInduction" }' "$here/induction-checks.txt"
  exit 0
fi
if [ "${FORMAL_LIST_GROUPS:-false}" = true ]; then
  printf '%s\n' "$groups"
  exit 0
fi
# The group must be one of the list, whole: a part of it, or two names, would select no line
# of induction-checks.txt and pass with nothing checked. grep reads each line of a pattern as a
# pattern of its own, so a value with a newline is refused first.
group=${FORMAL_GROUP:-}
if [ -n "$group" ] && { [[ "$group" == *$'\n'* ]] || ! grep -qxF -- "$group" <<<"$groups"; }; then
  echo "FORMAL_GROUP='$group' is none of: $(tr '\n' ' ' <<<"$groups")" >&2
  exit 2
fi

work=$(mktemp -d)
logs=${FORMAL_LOG_DIR:-$work/logs}
mkdir -p "$logs"
trap 'rm -rf "$work"' EXIT

python3 "$here/configs.py" --check

apalache_home=${APALACHE_HOME:-}
if [ -z "$apalache_home" ]; then
  apalache_home="$work/apalache"
  container=$(docker create --platform linux/amd64 "$APALACHE_IMAGE")
  docker cp --quiet "$container:/opt/apalache" "$apalache_home"
  docker rm "$container" >/dev/null
fi
(cd "$apalache_home" && sha256sum --check --strict --quiet <<<"$APALACHE_FILES_SHA256")
apalache="$apalache_home/bin/apalache-mc"
java -version 2>&1 | head -1
echo "Apalache ${APALACHE_VERSION}"

failures=0

# run <constants> <check>; sets status and log. A check named lemma:<Name> is the step check
# with the lemma alone as the invariant: IndInv /\ Next => Name'. A check named needed:<Name> is
# the step check of IndInv without that lemma (IndInvWithout<Name>).
run() {
  local constants=$1 kind=$2 init=IndInv inv=IndInv length=1
  case "$kind" in
    init) init=Init; length=0 ;;
    action) inv=ActionSafety ;;
    lemma:*) inv=${kind#lemma:} ;;
    needed:*) init=IndInvWithout${kind#needed:}; inv=$init ;;
    implied:*) inv=${kind#implied:}; length=0 ;;
  esac
  log="$logs/${constants}-${kind/:/-}.log"
  status=0
  (cd "$here" && sha256sum WorkflowRun.tla WorkflowRunInduction.tla MCWorkflowRunInduction.tla) > "$log"
  # The launcher runs $APALACHE_JAR when it is set: unset, it runs the checked jar.
  (cd "$here" && timeout --kill-after=30 "${APALACHE_MINUTES:-30}m" env -u APALACHE_JAR "$apalache" \
    --out-dir="$work/out/${constants}-${kind}" --run-dir="$work/run/${constants}-${kind}" \
    check --cinit="$constants" --init="$init" --next=Next --inv="$inv" --length="$length" \
    MCWorkflowRunInduction.tla) >> "$log" 2>&1 || status=$?
}

passed() { [ "$status" -eq "$EXIT_PASS" ] && grep -q 'The outcome is: NoError' "$log"; }
broken() { [ "$status" -eq "$EXIT_VIOLATION" ] && grep -q 'The outcome is: Error' "$log"; }

fail() {
  echo "FAIL  $1; full log: ${log}"
  tail -n 60 "$log"
  failures=$((failures + 1))
}

ran=0
while read -r check_group constants name expected; do
  case "$check_group" in '#'* | '') continue ;; esac
  [ -z "$group" ] || [ "$group" = "$check_group" ] || continue
  ran=$((ran + 1))
  if [[ "$expected" == lemma:* ]]; then
    started=$SECONDS
    run "$constants" "$expected"
    if broken; then
      echo "ok    ${name} breaks ${expected#lemma:} ($((SECONDS - started))s): the step check of the lemma finds a state, as expected"
    elif passed; then
      fail "${name}: ${expected#lemma:} still holds after a step with its guards off"
    else
      fail "${name} ${expected}: Apalache exited ${status}"
    fi
  elif [[ "$expected" == needed:* ]]; then
    started=$SECONDS
    run "$constants" "$expected"
    if broken; then
      echo "ok    ${expected#needed:} is needed ($((SECONDS - started))s): IndInv without it is not inductive, as expected"
    elif passed; then
      fail "${expected#needed:} is not needed: IndInv without it is still inductive; remove it"
    else
      fail "${name} ${expected}: Apalache exited ${status}"
    fi
  elif [[ "$expected" == implied:* ]]; then
    started=$SECONDS
    run "$constants" "$expected"
    if passed; then
      echo "ok    IndInv implies ${expected#implied:} ($((SECONDS - started))s): no state of IndInv breaks it"
    else
      fail "${name}: IndInv does not imply ${expected#implied:}, Apalache exited ${status}"
    fi
  elif [ "$expected" = pass ]; then
    for kind in init step action; do
      started=$SECONDS
      run "$constants" "$kind"
      if passed; then
        echo "ok    induction ${kind} ($((SECONDS - started))s): no state found"
      else
        fail "induction ${kind}: expected no state, Apalache exited ${status}"
      fi
    done
  else
    started=$SECONDS
    found=""
    for kind in step action; do
      run "$constants" "$kind"
      if broken; then found=$kind; break; fi
      passed || { fail "${name} ${kind}: Apalache exited ${status}"; continue 2; }
    done
    if [ -n "$found" ]; then
      echo "ok    ${name} ($((SECONDS - started))s): the ${found} check finds a state, as expected" \
        "($(grep -oE '(state|action) invariant [0-9]+ violated' "$log" | head -1))"
    else
      fail "${name}: the induction still holds with its guards off"
    fi
  fi
done < "$here/induction-checks.txt"

if [ "$ran" -eq 0 ]; then
  echo "FAIL  no induction check in group '${group}'"
  exit 1
fi
if [ "$failures" -gt 0 ]; then
  echo "${failures} induction check(s) failed"
  exit 1
fi
echo "every induction check gave the expected result"
