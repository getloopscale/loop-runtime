#!/usr/bin/env bash
# Checks that every group of TLA+ models the scripts know left the proof that
# its CI job ran it to the end: one file per group in the directory given,
# written by formal.yml after the group's script passed, naming that script. A
# group the matrix does not run, one whose job stopped early, or one run by
# another script than its own fails the run.
#
# Usage: formal/passed-groups.sh <directory of proofs>
set -euo pipefail

passed=${1:?usage: $0 <directory of proofs>}
here=$(cd "$(dirname "$0")" && pwd)

# Each group and the script that checks it: the groups of
# formal/delivery/check.sh, formal/runs/check.sh and formal/runs/induction.sh, and
# formal/sources/check.sh as one group.
delivery_groups=$(FORMAL_LIST_GROUPS=true "$here/delivery/check.sh" quick | sort -u)
[ -n "$delivery_groups" ] || { echo "formal/delivery/check.sh lists no group"; exit 1; }
runs_groups=$(FORMAL_LIST_GROUPS=true "$here/runs/check.sh" quick | sort -u)
[ -n "$runs_groups" ] || { echo "formal/runs/check.sh lists no group"; exit 1; }
induction_groups=$(FORMAL_LIST_GROUPS=true "$here/runs/induction.sh" quick | sort -u)
[ -n "$induction_groups" ] || { echo "formal/runs/induction.sh lists no group"; exit 1; }
expected=$( { awk '{ print $0 " formal/delivery/check.sh" }' <<<"$delivery_groups"; awk '{ print $0 " formal/runs/check.sh" }' <<<"$runs_groups"; awk '{ print $0 " formal/runs/induction.sh" }' <<<"$induction_groups"; echo "sources formal/sources/check.sh"; } | sort)

found=""
for proof in "$passed"/*; do
  [ -f "$proof" ] || continue
  read -r script _ <"$proof"
  found+="$(basename "$proof") ${script}"$'\n'
done
found=$(printf '%s' "$found" | sort)

if [ "$found" != "$expected" ]; then
  echo "the proofs of the groups do not match what the scripts check"
  echo "expected (group script):"; awk '{ print "  " $0 }' <<<"$expected"
  echo "found:"; awk '{ print "  " $0 }' <<<"${found:-(none)}"
  exit 1
fi
echo "every group passed: $(cut -d' ' -f1 <<<"$expected" | tr '\n' ' ')"
