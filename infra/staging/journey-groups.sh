#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# journey-groups.sh <command> <filter>...: runs `<command> <filter>` once for each filter,
# all of them at the same time, and exits 1 when any of them failed. infra/validate/validate.sh
# runs the staging journeys this way, one Ginkgo label filter per group: run one after
# another they took 23 minutes, most of it waiting on builds and rollouts.
#
# Every group runs to its end, whatever the others do. The output of each group is printed
# whole once all have ended, so the lines of two journeys never interleave, followed by one
# summary line per group with its exit code and how long it took.
#
# JOURNEY_GROUPS_MAX_PARALLEL caps how many groups run at a time (default: all of them). The
# groups start in the order given, the next one as soon as a running one ends, so the
# longest groups go first.
#
# JOURNEY_GROUPS_PRESSURE_DIR, a directory laid out as /proc/pressure, holds the next group back
# while the host is under pressure: while the avg10 of the "some" line of its cpu file is above
# JOURNEY_GROUPS_MAX_CPU_PRESSURE, or that of its memory file above
# JOURNEY_GROUPS_MAX_MEMORY_PRESSURE (percent of the time some task stalled), it reads them again
# every JOURNEY_GROUPS_PRESSURE_POLL seconds (default 5). A group also waits until
# JOURNEY_GROUPS_START_GAP seconds (default 0) passed since the one before it started, so the
# first deploy of that group shows in the pressure before the next is let in. A group starts
# whatever the pressure when no other group runs, so a loaded host slows the round and never
# stops it. Each hold is named in the output as it starts and ends.
#
# JOURNEY_GROUPS_EXTRA_ADMIT_CMD names a command that lets in the groups beyond the first
# JOURNEY_GROUPS_BASE_PARALLEL: their load lands on a second machine that also serves
# production (infra/staging/host2-gate.sh). Whenever at least that many groups run, the command
# runs every JOURNEY_GROUPS_EXTRA_POLL seconds (default 30), to the end of the round, so it keeps
# reading that machine while the groups it let in run; a group beyond the base starts only once
# it exits 0. Its output is printed when its exit code changes.
#
# JOURNEY_GROUPS_DURATIONS names the file that records how long each group takes
# (journey-plan.sh), and JOURNEY_GROUPS_DEADLINE the time, in seconds since the epoch, by which
# the round must end. A group whose recorded time would take it past the deadline is not started:
# its output says so, <n>.refused marks it in JOURNEY_GROUPS_WORK_DIR, and it counts as failed (exit 124), where the unit's time limit used to cut
# it halfway (#1123). Once every group ended, a group that took more than 20% over its recorded
# time is named in a warning, so the file does not age without anyone noticing.
#
# JOURNEY_GROUPS_WORK_DIR, an empty directory, receives <n>.out while group n runs and
# <n>.result once it ended, so a caller that is stopped still has what each group had printed.
# Without it they go to a temporary directory.
set -uo pipefail

[[ $# -ge 2 ]] || { echo "usage: journey-groups.sh <command> <filter>..." >&2; exit 2; }
cmd=$1
shift
max_parallel=${JOURNEY_GROUPS_MAX_PARALLEL:-$#}
[[ "$max_parallel" =~ ^[1-9][0-9]*$ ]] || { echo "journey-groups.sh: JOURNEY_GROUPS_MAX_PARALLEL is not a positive number: $max_parallel" >&2; exit 2; }

pressure_dir=${JOURNEY_GROUPS_PRESSURE_DIR:-}
max_cpu=${JOURNEY_GROUPS_MAX_CPU_PRESSURE:-}
max_memory=${JOURNEY_GROUPS_MAX_MEMORY_PRESSURE:-}
poll=${JOURNEY_GROUPS_PRESSURE_POLL:-5}
start_gap=${JOURNEY_GROUPS_START_GAP:-0}
number='^[0-9]+([.][0-9]+)?$'
[[ "$start_gap" =~ $number ]] || { echo "journey-groups.sh: JOURNEY_GROUPS_START_GAP is not a number of seconds: $start_gap" >&2; exit 2; }
if [[ -n "$pressure_dir" ]]; then
  [[ "$max_cpu" =~ $number && "$max_memory" =~ $number ]] ||
    { echo "journey-groups.sh: JOURNEY_GROUPS_PRESSURE_DIR needs JOURNEY_GROUPS_MAX_CPU_PRESSURE and JOURNEY_GROUPS_MAX_MEMORY_PRESSURE in percent, not '$max_cpu' and '$max_memory'" >&2; exit 2; }
  [[ "$poll" =~ $number ]] || { echo "journey-groups.sh: JOURNEY_GROUPS_PRESSURE_POLL is not a number of seconds: $poll" >&2; exit 2; }
fi

# stall <resource>: the avg10 of the "some" line of the pressure file of the resource. A file that
# cannot be read or holds no such line ends the run: a gate that cannot see the host must not
# let every group in.
stall() {
  local value
  value=$(awk '$1 == "some" { for (i = 2; i <= NF; i++) if ($i ~ /^avg10=/) { sub(/^avg10=/, "", $i); print $i } }' "$pressure_dir/$1" 2>/dev/null)
  [[ "$value" =~ $number ]] || { echo "journey-groups.sh: no avg10 on the some line of $pressure_dir/$1" >&2; exit 2; }
  echo "$value"
}
above() { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a > b) }'; }

# admit <n> <filter>: returns once group n may start, by the start gap and the host's pressure,
# or at once when no other group runs.
last_start=""
admit() {
  local label="journey group $(( $1 + 1 )) ($2)" waited="" cpu memory reason
  if [[ -n "$last_start" ]] && (( $(jobs -rp | wc -l) > 0 )); then
    local gap_left
    gap_left=$(awk -v gap="$start_gap" -v last="$last_start" -v now="$EPOCHREALTIME" 'BEGIN { left = gap - (now - last); printf "%.3f", (left > 0 ? left : 0) }')
    above "$gap_left" 0 && sleep "$gap_left"
  fi
  [[ -n "$pressure_dir" ]] || return 0
  local held_at=$SECONDS
  while (( $(jobs -rp | wc -l) > 0 )); do
    # The groups already running end first, so none outlives the run that started it.
    cpu=$(stall cpu) || { wait; exit 2; }
    memory=$(stall memory) || { wait; exit 2; }
    reason=""
    above "$cpu" "$max_cpu" && reason="CPU pressure ${cpu}% is above ${max_cpu}%"
    above "$memory" "$max_memory" && reason="${reason:+$reason and }memory pressure ${memory}% is above ${max_memory}%"
    [[ -n "$reason" ]] || break
    [[ -n "$waited" ]] || echo "$label held: $reason (avg10)"
    waited=yes
    sleep "$poll"
  done
  [[ -z "$waited" ]] || echo "$label let in after $(( SECONDS - held_at ))s held by the host's pressure"
}

extra_cmd=${JOURNEY_GROUPS_EXTRA_ADMIT_CMD:-}
base=${JOURNEY_GROUPS_BASE_PARALLEL:-$max_parallel}
extra_poll=${JOURNEY_GROUPS_EXTRA_POLL:-30}
if [[ -n "$extra_cmd" ]]; then
  [[ "$base" =~ ^[1-9][0-9]*$ ]] || { echo "journey-groups.sh: JOURNEY_GROUPS_BASE_PARALLEL is not a positive number: $base" >&2; exit 2; }
  [[ "$extra_poll" =~ $number ]] || { echo "journey-groups.sh: JOURNEY_GROUPS_EXTRA_POLL is not a number of seconds: $extra_poll" >&2; exit 2; }
fi

# extra_admits: runs the extra admission command once, printing its output when its exit code
# is not the last one's, and returns that code.
extra_last=""
extra_admits() {
  local out code
  out=$(bash -c "$extra_cmd" 2>&1)
  code=$?
  if [[ "$code" != "$extra_last" ]]; then
    [[ -z "$out" ]] || echo "$out"
    if (( code == 0 )); then echo "groups beyond $base let in by: $extra_cmd"; else echo "groups beyond $base held by: $extra_cmd (exit $code)"; fi
  fi
  extra_last=$code
  return "$code"
}

# nap: sleeps JOURNEY_GROUPS_EXTRA_POLL seconds, or less when a group ends meanwhile.
nap() {
  local from=$EPOCHREALTIME running
  running=$(jobs -rp | wc -l)
  while above "$extra_poll" "$(awk -v from="$from" -v now="$EPOCHREALTIME" 'BEGIN { print now - from }')"; do
    (( $(jobs -rp | wc -l) == running )) || return 0
    sleep 0.2
  done
}

# slot: returns once one more group may run, by the cap and, beyond the base, the extra
# admission command.
slot() {
  local running
  while :; do
    running=$(jobs -rp | wc -l)
    if [[ -z "$extra_cmd" ]] || (( running < base )); then
      (( running < max_parallel )) && return
      wait -n
      continue
    fi
    if extra_admits && (( running < max_parallel )); then
      return
    fi
    nap
  done
}

if [[ -n "$pressure_dir" ]]; then
  stall cpu >/dev/null || exit 2
  stall memory >/dev/null || exit 2
fi

durations=${JOURNEY_GROUPS_DURATIONS:-}
deadline=${JOURNEY_GROUPS_DEADLINE:-}
if [[ -n "$deadline" ]]; then
  [[ "$deadline" =~ ^[0-9]+$ ]] || { echo "journey-groups.sh: JOURNEY_GROUPS_DEADLINE is not a time in seconds: $deadline" >&2; exit 2; }
  [[ -n "$durations" ]] || { echo "journey-groups.sh: JOURNEY_GROUPS_DEADLINE needs JOURNEY_GROUPS_DURATIONS" >&2; exit 2; }
fi
[[ -z "$durations" || -r "$durations" ]] || { echo "journey-groups.sh: cannot read JOURNEY_GROUPS_DURATIONS $durations" >&2; exit 2; }

# recorded <filter>: the seconds the durations file records for the group, or nothing.
recorded() {
  [[ -n "$durations" ]] || return 0
  jq -r --arg group "$1" '.groups[$group].seconds // empty' "$durations"
}
clock() { date -u -d "@$1" +%H:%M:%SZ; }

work=${JOURNEY_GROUPS_WORK_DIR:-}
if [[ -z "$work" ]]; then
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
fi
declare -a pids=() filters=("$@")

for i in "${!filters[@]}"; do
  slot
  admit "$i" "${filters[$i]}"
  if [[ -n "$deadline" ]]; then
    expected=$(recorded "${filters[$i]}")
    now=$(date +%s)
    if [[ -z "$expected" ]]; then
      echo "journey group $((i + 1)) (${filters[$i]}) not started: $durations records no duration for it" >"$work/$i.out"
      touch "$work/$i.refused"
      echo "124 0" >"$work/$i.result"
      continue
    fi
    if (( now + expected > deadline )); then
      echo "journey group $((i + 1)) (${filters[$i]}) not started: it takes about ${expected}s by $durations and would end at $(clock $((now + expected))), past the round's deadline $(clock "$deadline")" >"$work/$i.out"
      touch "$work/$i.refused"
      echo "124 0" >"$work/$i.result"
      continue
    fi
  fi
  (
    start=$SECONDS
    "$cmd" "${filters[$i]}" >"$work/$i.out" 2>&1
    code=$?
    echo "$code $((SECONDS - start))" >"$work/$i.result"
  ) &
  pids+=("$!")
  last_start=$EPOCHREALTIME
done
# The extra admission command keeps reading while the groups it let in run.
if [[ -n "$extra_cmd" ]]; then
  while (( $(jobs -rp | wc -l) >= base )); do
    extra_admits
    nap
  done
fi
(( ${#pids[@]} == 0 )) || wait "${pids[@]}"

failed=0
for i in "${!filters[@]}"; do
  echo "=== journey group $((i + 1)): ${filters[$i]}"
  cat "$work/$i.out"
done
for i in "${!filters[@]}"; do
  read -r code took <"$work/$i.result" || { code=1 took=0; }
  echo "journey group $((i + 1)) (${filters[$i]}) exited $code after ${took}s"
  (( code == 0 )) || failed=1
done
for i in "${!filters[@]}"; do
  read -r code took <"$work/$i.result" || continue
  expected=$(recorded "${filters[$i]}")
  if [[ -n "$expected" ]] && (( took * 100 > expected * 120 )); then
    echo "warning: journey group $((i + 1)) (${filters[$i]}) took ${took}s, more than 20% over the ${expected}s $durations records: update the file by pull request, citing this round"
  fi
done
exit "$failed"
