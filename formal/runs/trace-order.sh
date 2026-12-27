#!/usr/bin/env bash
# Passes when the counterexample in a TLC log takes the given steps in this order, with any
# other steps between them. A step is an action with its arguments as TLC prints it, such as
# ReportArrive(2); a step given without arguments, such as AckArrive, matches the action with
# any arguments. TLC may interleave unrelated steps differently from one machine to another,
# so a mutant's trace is checked by its causal steps, not by its length.
#
# Usage: formal/runs/trace-order.sh <TLC log> <step>[,<step>...]
set -euo pipefail

log=${1:?usage: $0 <TLC log> <step>[,<step>...]}
order=${2:?usage: $0 <TLC log> <step>[,<step>...]}

IFS=, read -r -a want <<<"$order"
next=0
while read -r step; do
  [ "$next" -lt "${#want[@]}" ] || break
  w=${want[$next]}
  if [ "$step" = "$w" ] || { [ "${w%%(*}" = "$w" ] && [ "${step%%(*}" = "$w" ]; }; then
    next=$((next + 1))
  fi
done < <(sed -nE 's/^State [0-9]+: <([A-Za-z]+(\([^)]*\))?)( line [0-9]+.*)?>$/\1/p' "$log")

if [ "$next" -lt "${#want[@]}" ]; then
  echo "the counterexample does not take ${order//,/ then } in this order (step $((next + 1)), ${want[$next]}, is missing)"
  exit 1
fi
