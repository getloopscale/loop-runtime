#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-record.sh <root> <name> <exit code>: appends the gate <name>'s round to <root>/gate-ledger.tsv
# on the ops host, once, after `heavy-gate.sh result` gave its verdict. Nothing kept which gates
# went green and how long they took, so no one could say how long a change waits for its gate.
#
# The line holds, tab separated: the name, head, base and suites start recorded in
# <root>/<name>.started, when the round started and ended (UTC), the verdict (GREEN or RED, from the
# last VERDICT line of <root>/<name>.verdict; RED when there is none or the exit code is not 0) and how many lines of that
# verdict name GATE-BLIND, and the mode: fast when <root>/<name>.mode says so (a fast gate does not
# compare with the base), full otherwise. The ledger is only appended to; a later result of the same round adds
# nothing (<root>/<name>.recorded).
set -euo pipefail
[ $# = 3 ] || { echo "usage: gate-record.sh <root> <name> <exit code>" >&2; exit 2; }
root=$1 name=$2 rc=$3
[[ $name =~ ^[a-z0-9][a-z0-9-]*$ ]] || { echo "gate-record.sh: name '$name' is not lower case letters, digits and dashes" >&2; exit 2; }
[[ $rc =~ ^[0-9]+$ ]] || { echo "gate-record.sh: exit code '$rc' is not a number" >&2; exit 2; }
started_file=$root/$name.started verdict_file=$root/$name.verdict ledger=$root/gate-ledger.tsv
[ -s "$started_file" ] || { echo "gate-record.sh: $started_file is missing: start did not record the round" >&2; exit 1; }
read -r started head base suites < "$started_file"
[[ $started =~ ^[0-9]+$ && $head =~ ^[0-9a-f]{40}$ && $base =~ ^[0-9a-f]{40}$ ]] ||
  { echo "gate-record.sh: $started_file holds no start time, head and base" >&2; exit 1; }
[ "$(cat "$root/$name.recorded" 2> /dev/null)" != "$started" ] || exit 0

[ -f "$verdict_file" ] || { echo "gate-record.sh: $verdict_file is missing: result wrote no verdict" >&2; exit 1; }
verdict=$(sed -n 's/^VERDICT \(GREEN\|RED\)$/\1/p' "$verdict_file" | tail -n 1)
# A nonzero exit is never green, whatever the last VERDICT line says (the changelog check adds RED).
if [ "$rc" != 0 ]; then
  verdict=RED
elif [ -z "$verdict" ]; then
  verdict=RED
fi
mode=full
if [ -f "$root/$name.mode" ]; then
  mode=$(cat "$root/$name.mode")
  [[ $mode =~ ^(fast|full)$ ]] || { echo "gate-record.sh: $root/$name.mode says '$mode', want fast or full" >&2; exit 1; }
fi
blind=$(awk '/GATE-BLIND/ { n++ } END { print n + 0 }' "$verdict_file")
iso() { date -u -d "@$1" +%Y-%m-%dT%H:%M:%SZ; }
line=$(printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s' "$name" "$head" "$base" "${suites// /,}" "$(iso "$started")" "$(iso "$(date +%s)")" "$verdict" "$blind" "$mode")
(
  flock 9
  [ -s "$ledger" ] || printf '# name\thead\tbase\tsuites\tstarted\tended\tverdict\tgate_blind_lines\tmode\n' >> "$ledger"
  printf '%s\n' "$line" >> "$ledger"
) 9>> "$ledger.lock"
echo "$started" > "$root/$name.recorded"
echo "gate-record.sh: $line"
