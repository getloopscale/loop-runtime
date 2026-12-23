#!/usr/bin/env bash
# Checks that every group of TLA+ models the scripts know left the proof that
# its CI job ran it to the end: one file per group in the directory given,
# written by formal.yml after the group's script passed. A group the matrix
# does not run, or one whose job stopped early, has no file and fails the run.
#
# Usage: formal/passed-groups.sh <directory of proofs>
set -euo pipefail

passed=${1:?usage: $0 <directory of proofs>}
here=$(cd "$(dirname "$0")" && pwd)

# The groups of formal/delivery/check.sh, and formal/sources/check.sh as one.
expected=$({ FORMAL_LIST_GROUPS=true "$here/delivery/check.sh" quick; echo sources; } | sort -u)
found=$(find "$passed" -maxdepth 1 -type f -printf '%f\n' 2>/dev/null | sort -u)

missing=$(comm -23 <(printf '%s\n' "$expected") <(printf '%s\n' "$found"))
unknown=$(comm -13 <(printf '%s\n' "$expected") <(printf '%s\n' "$found"))
if [ -n "$missing" ] || [ -n "$unknown" ]; then
  [ -z "$missing" ] || echo "no job proved these groups passed: $(tr "\n" " " <<<"$missing")"
  [ -z "$unknown" ] || echo "proofs of groups no script knows: $(tr "\n" " " <<<"$unknown")"
  exit 1
fi
echo "every group passed: $(tr "\n" " " <<<"$expected")"
