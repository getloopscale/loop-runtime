#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# journey-plan.sh: plans a validation round from the durations an environment records
# (infra/validate/environments/<environment>-journey-durations.json).
#
#   journey-plan.sh order <durations> <group>...
#       prints the groups longest first, one per line; groups of the same length keep the order
#       they were given in. journey-groups.sh starts them in that order, so the longest group
#       never waits for a place at the end of a round (#1123).
#   journey-plan.sh budget <durations> <places> <screens identity> <group>...
#       prints the seconds a round needs: the slowest of the groups' total over the places, the
#       end of the longest-first schedule on those places, and the end of the screen pass (it
#       starts once every group of its identity ended, or after the last group when none is
#       of that identity), plus 15%, plus the preamble before the first group, rounded up.
#
# Both refuse, naming them, the groups the file does not record and the entries of the file no
# group has: either means the file no longer describes the round.
#
# The file is changed by pull request only, with the numbers of the round it took them from.
set -euo pipefail

usage() {
  echo "usage: journey-plan.sh order <durations> <group>... | budget <durations> <places> <screens identity> <group>..." >&2
  exit 2
}
[[ $# -ge 2 ]] || usage
command=$1 durations=$2
shift 2
[[ -r "$durations" ]] || { echo "journey-plan.sh: cannot read $durations" >&2; exit 2; }

places="" identity=""
case "$command" in
  order) ;;
  budget)
    [[ $# -ge 2 ]] || usage
    places=$1 identity=$2
    shift 2
    [[ "$places" =~ ^[1-9][0-9]*$ ]] || { echo "journey-plan.sh: places is not a positive number: $places" >&2; exit 2; }
    ;;
  *) usage ;;
esac
[[ $# -ge 1 ]] || usage

problems=$(jq -r '
  (.groups | keys) as $recorded
  | ($ARGS.positional - $recorded | map("no duration recorded for the group \"\(.)\"")) +
    ($recorded - $ARGS.positional | map("a duration is recorded for \"\(.)\", which is no group")) +
    ([.groups[] | select((.seconds | type) != "number" or .seconds <= 0)] | if length > 0 then ["a group duration is not a positive number"] else [] end)
  | .[]' --args "$@" <"$durations")
if [[ -n "$problems" ]]; then
  echo "journey-plan.sh: $durations does not describe this round:" >&2
  while IFS= read -r line; do echo "  $line"; done <<<"$problems" >&2
  exit 1
fi

if [[ "$command" == order ]]; then
  jq -r '
    .groups as $d
    | [$ARGS.positional | to_entries[] | {name: .value, index: .key, seconds: $d[.value].seconds}]
    | sort_by(-.seconds, .index) | .[].name' --args "$@" <"$durations"
  exit 0
fi

jq -r --argjson places "$places" --arg identity "$identity" '
  . as $file
  | .groups as $d
  | [$ARGS.positional | to_entries[] | {name: .value, index: .key, seconds: $d[.value].seconds}]
  | sort_by(-.seconds, .index) as $ordered
  # Each group takes the place that frees first, as journey-groups.sh starts them.
  | (reduce $ordered[] as $g ({free: [range($places) | 0], ends: []};
      (.free | min) as $start
      | (.free | index($start)) as $place
      | .free[$place] = $start + $g.seconds
      | .ends += [{name: $g.name, end: ($start + $g.seconds)}])) as $schedule
  | ($schedule.ends | map(.end) | max) as $last
  | ([$schedule.ends[] | select(.name | startswith($identity + ":")) | .end] | if length > 0 then max else $last end) as $screens_ready
  | ([$ordered[].seconds] | add / $places) as $even
  | ([$even, $last, $screens_ready + ($file.screens.seconds // 0)] | max) as $round
  | ($round * 1.15 + ($file.preamble.seconds // 0)) | ceil' --args "$@" <"$durations"
