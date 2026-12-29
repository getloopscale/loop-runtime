#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# journey-impact.sh: picks the journey groups a change can break, from the paths it changed.
#
#   journey-impact.sh <rules> <checkout> <base> <head> <group>...
#
# <rules> is journey-impact.json next to this script. Each path changed between <base> and
# <head> in the git checkout <checkout> is matched against the rules by its longest prefix, and
# the rule names the journeys it reaches: "all", a list of journey labels, or an empty list for
# a path no deployed component reads. "screens" in a list is the screen pass. A file of the
# dogfood suite that declares journey labels (Label("live", "dogfood", "<label>")) reaches
# those journeys alone; any other file of the suite reaches all of them, since the suite is one
# Go package. A path no rule matches reaches all of them, and so does a <base> that is not an
# ancestor of <head>.
#
# Prints the groups of <group>... (each "<identity>: <label filter>") that hold a journey the
# change reaches, one per line and in the order given, then "screens" when the screen pass is
# reached. Prints the reason of each choice on stderr. Exits 2 when it cannot read its inputs.
set -euo pipefail

[[ $# -ge 4 ]] || { echo "usage: journey-impact.sh <rules> <checkout> <base> <head> <group>..." >&2; exit 2; }
rules=$1 checkout=$2 base=$3 head=$4
shift 4
groups=("$@")
[[ -r "$rules" ]] || { echo "journey-impact.sh: cannot read $rules" >&2; exit 2; }
jq -e '.rules | type == "array"' "$rules" >/dev/null || { echo "journey-impact.sh: $rules has no rules array" >&2; exit 2; }
git -C "$checkout" cat-file -e "$head^{commit}" 2>/dev/null || { echo "journey-impact.sh: $head is no commit of $checkout" >&2; exit 2; }

DOGFOOD=infra/tests/livetest/dogfood/

all() {
  echo "every journey group: $1" >&2
  printf '%s\n' "${groups[@]}" screens
  exit 0
}

if [[ -z "$base" ]] || ! git -C "$checkout" cat-file -e "$base^{commit}" 2>/dev/null; then
  all "no earlier green round to compare with"
fi
git -C "$checkout" merge-base --is-ancestor "$base" "$head" || all "${base:0:7} is not an ancestor of ${head:0:7}"
mapfile -t paths < <(git -C "$checkout" diff --name-only --no-renames "$base" "$head")
(( ${#paths[@]} > 0 )) || echo "no path changed between ${base:0:7} and ${head:0:7}" >&2

declare -A reached=()
for path in "${paths[@]}"; do
  if [[ "$path" == "$DOGFOOD"*.go ]]; then
    labels=$(git -C "$checkout" show "$head:$path" 2>/dev/null \
      | grep -oE 'Label\("live", "dogfood", "[^"]+"' | sed -E 's/.*"([^"]+)"$/\1/' | sort -u || true)
    [[ -n "$labels" ]] || all "$path is shared by every journey of the suite"
    echo "$path reaches $(tr '\n' ' ' <<<"$labels")" >&2
    while read -r label; do reached[$label]=1; done <<<"$labels"
    continue
  fi
  rule=$(jq -c --arg path "$path" '[.rules[] | select(.prefix as $p | $path | startswith($p))]
    | sort_by(.prefix | length) | last // empty' "$rules")
  [[ -n "$rule" ]] || all "no rule matches $path"
  if jq -e '.journeys == "all"' <<<"$rule" >/dev/null; then
    all "$path is under $(jq -r .prefix <<<"$rule")"
  fi
  while read -r label; do
    [[ -n "$label" ]] && reached[$label]=1
  done < <(jq -r '.journeys[]' <<<"$rule")
  echo "$path, under $(jq -r .prefix <<<"$rule"), reaches $(jq -r '.journeys | if length == 0 then "no journey" else join(" ") end' <<<"$rule")" >&2
done

for group in "${groups[@]}"; do
  filter="${group#*: }"
  while read -r journey; do
    if [[ -n "${reached[$journey]:-}" ]]; then
      echo "$group"
      break
    fi
  done <<<"${filter// || /$'\n'}"
done
[[ -z "${reached[screens]:-}" ]] || echo screens
