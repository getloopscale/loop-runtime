#!/usr/bin/env bash
# Checks that every group of TLA+ models the scripts know left the proof that
# its CI job ran it to the end: one file per group in the directory given,
# written by formal.yml after the group's script passed, naming that script, the
# profile quick and the commit the job checked out. A group the matrix does not
# run, one whose job stopped early, one run by another script than its own, and
# a proof of another profile or another commit fail the run.
#
# Usage: formal/passed-groups.sh <directory of proofs> <commit the run checked out>
set -euo pipefail

usage="usage: $0 <directory of proofs> <commit the run checked out>"
[ "$#" -eq 2 ] || { echo "$usage" >&2; echo "the commit is not a full commit SHA: none given" >&2; exit 2; }
passed=$1
commit=$2
[[ $commit =~ ^[0-9a-f]{40}$ ]] || { echo "$usage" >&2; echo "the commit is not a full commit SHA: '$commit'" >&2; exit 2; }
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
wrong=""
reused=""
for proof in "$passed"/*; do
  [ -f "$proof" ] || continue
  group=$(basename "$proof")
  line=$(head -n 1 "$proof")
  read -r script profile sha rest <<<"$line"
  [ "$profile" = quick ] || wrong+="  $group: profile ${profile:-(none)}, not quick"$'\n'
  [ "$sha" = "$commit" ] || wrong+="  $group: commit ${sha:-(none)}, not $commit"$'\n'
  # A job that reused the result of an earlier run with the same inputs names that run
  # (.github/scripts/formal_group_inputs.py).
  # A group a merge group's changes did not reach names the base its result stands on
  # (formal_group_inputs.py touched).
  if [[ $rest =~ ^reused\ [0-9]+$ ]] || [[ $rest =~ ^untouched\ [0-9a-f]{40}$ ]]; then
    reused+="  $group: ${rest}"$'\n'
  elif [ -n "$rest" ]; then
    wrong+="  $group: text after the commit: $rest"$'\n'
  fi
  found+="$group ${script}"$'\n'
done
found=$(printf '%s' "$found" | sort)

failed=false
if [ "$found" != "$expected" ]; then
  echo "the proofs of the groups do not match what the scripts check"
  echo "expected (group script):"; awk '{ print "  " $0 }' <<<"$expected"
  echo "found:"; awk '{ print "  " $0 }' <<<"${found:-(none)}"
  failed=true
fi
if [ -n "$wrong" ]; then
  echo "the proofs must name the profile quick and the commit $commit:"
  printf '%s' "$wrong"
  failed=true
fi
[ "$failed" = false ] || exit 1
echo "every group passed on $commit: $(cut -d' ' -f1 <<<"$expected" | tr '\n' ' ')"
[ -z "$reused" ] || { echo "reused from an earlier run with the same inputs:"; printf '%s' "$reused"; }
