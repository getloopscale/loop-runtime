#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# host2-gate.sh, run on the staging host: decides whether the validate may run journey groups
# beyond the staging host's own places, whose builds and apps land on the zone host's nodes
# (zone us-east-1c). The zone host also runs the single host production (infra/prod-host), so
# staging backs off there as soon as production could feel it. journey-groups.sh runs `check`
# as its JOURNEY_GROUPS_EXTRA_ADMIT_CMD.
#
#   host2-gate.sh check
#       One reading, then exits 0 when the groups beyond the base may run and 1 when not. A
#       reading is under pressure when the share of the last HOST2_GATE_SAMPLE_SECONDS in which
#       some task on the zone host waited for CPU is above HOST2_GATE_MAX_CPU_PRESSURE percent,
#       or for memory above HOST2_GATE_MAX_MEMORY_PRESSURE (its node exporter, zone-host.sh
#       exporter); when the slowest of HOST2_GATE_PROD_PROBES requests to production took
#       longer than HOST2_GATE_PROD_MAX_MS, or more than twice the baseline's tail, from the request
#       sent to its first byte, or answered a 5xx; or when any of these cannot be read: a gate
#       that cannot see production must not let staging in.
#       The first reading under pressure cordons the zone's nodes in every cluster of
#       HOST2_GATE_CONTEXTS, so no new pod lands there. A cordon leaves the pods already there
#       running, so after HOST2_GATE_THROTTLE_AFTER more readings in a row under pressure the
#       staging node containers on the zone host's engine (HOST2_GATE_DOCKER_HOST) are held to
#       HOST2_GATE_THROTTLE_CPUS CPUs each: their builds and apps slow down and none fails. Only
#       after HOST2_GATE_DRAIN_AFTER more readings under pressure are the build pods on the zone's
#       nodes of HOST2_GATE_DRAIN_CONTEXT deleted, and the drain is raised as an alarm: a build
#       step has no retry of its own, so the journey that waited on that build may fail, and the
#       alarm says why. After HOST2_GATE_CLEAR_AFTER readings in a row without pressure the
#       containers get their CPUs back, the nodes are uncordoned and the gate opens again.
#   host2-gate.sh baseline
#       HOST2_GATE_BASELINE_PROBES requests to production, their 99th percentile kept as the
#       baseline in HOST2_GATE_STATE_DIR: a reading's slowest answer is set against the slow
#       end of production at rest, which ran 47 ms against a median of 25 ms on 2026-12-31.
#       Run it with no validate running on the zone host.
#   host2-gate.sh release
#       Uncordons the zone's nodes and opens the gate.
#
# The state (open, cordoned, throttled or drained, and the readings in a row) lives in
# HOST2_GATE_STATE_DIR. It reads the exporter and production's public address, and acts through
# the clusters' API and, for the CPU hold alone, the zone host's engine as the provisioner does.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
state_dir=${HOST2_GATE_STATE_DIR:-/var/lib/loop-runtime-staging/host2-gate}
metrics_url=${HOST2_GATE_METRICS_URL:-http://10.78.0.2:9100/metrics}
sample=${HOST2_GATE_SAMPLE_SECONDS:-10}
max_cpu=${HOST2_GATE_MAX_CPU_PRESSURE:-20}
max_memory=${HOST2_GATE_MAX_MEMORY_PRESSURE:-2}
prod_url=${HOST2_GATE_PROD_URL:-https://app.getloopscale.com/sessions/whoami}
probes=${HOST2_GATE_PROD_PROBES:-10}
baseline_probes=${HOST2_GATE_BASELINE_PROBES:-60}
prod_max_ms=${HOST2_GATE_PROD_MAX_MS:-800}
zone=${HOST2_GATE_ZONE:-us-east-1c}
read -r -a contexts <<<"${HOST2_GATE_CONTEXTS:-build cell-0 cell-1}"
drain_context=${HOST2_GATE_DRAIN_CONTEXT:-build}
drain_selector=${HOST2_GATE_DRAIN_SELECTOR:-workflows.argoproj.io/workflow}
throttle_after=${HOST2_GATE_THROTTLE_AFTER:-3}
throttle_cpus=${HOST2_GATE_THROTTLE_CPUS:-1}
docker_host=${HOST2_GATE_DOCKER_HOST:-ssh://loopscale-zone@10.78.0.2}
node_prefix=${HOST2_GATE_NODE_PREFIX:-eks-us-east-1-loop-runtime-staging-}
drain_after=${HOST2_GATE_DRAIN_AFTER:-3}
clear_after=${HOST2_GATE_CLEAR_AFTER:-3}
alarm=${HOST2_GATE_ALARM_CMD:-bash $here/alarm.sh raise}

fail() { echo "host2-gate.sh: $*" >&2; exit 2; }
number='^[0-9]+([.][0-9]+)?$'
for pair in "HOST2_GATE_SAMPLE_SECONDS=$sample" "HOST2_GATE_MAX_CPU_PRESSURE=$max_cpu" "HOST2_GATE_MAX_MEMORY_PRESSURE=$max_memory" "HOST2_GATE_PROD_MAX_MS=$prod_max_ms" "HOST2_GATE_THROTTLE_CPUS=$throttle_cpus"; do
  [[ "${pair#*=}" =~ $number ]] || fail "${pair%%=*} is not a number: ${pair#*=}"
done
for pair in "HOST2_GATE_PROD_PROBES=$probes" "HOST2_GATE_BASELINE_PROBES=$baseline_probes" "HOST2_GATE_THROTTLE_AFTER=$throttle_after" "HOST2_GATE_DRAIN_AFTER=$drain_after" "HOST2_GATE_CLEAR_AFTER=$clear_after"; do
  [[ "${pair#*=}" =~ ^[1-9][0-9]*$ ]] || fail "${pair%%=*} is not a positive number: ${pair#*=}"
done
mkdir -p "$state_dir" || fail "cannot create $state_dir"

# load / save: the gate's state, its readings under pressure and clear in a row.
gate=open pressed=0 clear=0
load() {
  if [[ -s "$state_dir/state" ]]; then
    read -r gate pressed clear <"$state_dir/state" || fail "cannot read $state_dir/state"
  fi
  [[ "$gate" =~ ^(open|cordoned|throttled|drained)$ && "$pressed" =~ ^[0-9]+$ && "$clear" =~ ^[0-9]+$ ]] ||
    fail "$state_dir/state holds '$gate $pressed $clear', not a gate state"
}
save() { echo "$gate $pressed $clear" >"$state_dir/state.new" && mv -f "$state_dir/state.new" "$state_dir/state"; }

# metric <name> <metrics>: the value of an unlabelled metric in the exporter's answer.
metric() { awk -v name="$1" '$1 == name { print $2 }' <<<"$2"; }

# pressure_reasons: one line per sign the zone host is under pressure, none when it is not.
# The interval is the exporter's own clock (node_time_seconds), so a slow scrape does not
# stretch it.
pressure_reasons() {
  local first second v t1 t2 cpu1 cpu2 mem1 mem2 cpu memory
  first=$(curl -fsS --max-time 5 "$metrics_url" 2>&1) || { echo "cannot read the zone host's pressure at $metrics_url: $first"; return; }
  sleep "$sample"
  second=$(curl -fsS --max-time 5 "$metrics_url" 2>&1) || { echo "cannot read the zone host's pressure at $metrics_url: $second"; return; }
  t1=$(metric node_time_seconds "$first") t2=$(metric node_time_seconds "$second")
  cpu1=$(metric node_pressure_cpu_waiting_seconds_total "$first") cpu2=$(metric node_pressure_cpu_waiting_seconds_total "$second")
  mem1=$(metric node_pressure_memory_waiting_seconds_total "$first") mem2=$(metric node_pressure_memory_waiting_seconds_total "$second")
  for v in "$t1" "$t2" "$cpu1" "$cpu2" "$mem1" "$mem2"; do
    [[ "$v" =~ ^[0-9.e+-]+$ ]] || { echo "the zone host's exporter has no pressure counters or clock at $metrics_url"; return; }
  done
  awk -v a="$t1" -v b="$t2" 'BEGIN { exit !(b > a) }' || { echo "the zone host's exporter clock did not move between two readings"; return; }
  cpu=$(awk -v a="$cpu1" -v b="$cpu2" -v t1="$t1" -v t2="$t2" 'BEGIN { printf "%.1f", (b - a) / (t2 - t1) * 100 }')
  memory=$(awk -v a="$mem1" -v b="$mem2" -v t1="$t1" -v t2="$t2" 'BEGIN { printf "%.1f", (b - a) / (t2 - t1) * 100 }')
  if awk -v v="$cpu" -v m="$max_cpu" 'BEGIN { exit !(v > m) }'; then echo "the zone host's CPU pressure is ${cpu}%, above ${max_cpu}%"; fi
  if awk -v v="$memory" -v m="$max_memory" 'BEGIN { exit !(v > m) }'; then echo "the zone host's memory pressure is ${memory}%, above ${max_memory}%"; fi
}

# probe <n>: n requests to production, one line each: the HTTP code and the milliseconds from
# the request sent to the first byte of the answer.
probe() {
  local i line
  for ((i = 0; i < $1; i++)); do
    line=$(curl -sS -o /dev/null --max-time 10 -w '%{http_code} %{time_pretransfer} %{time_starttransfer}' "$prod_url" 2>/dev/null)
    awk '{ printf "%s %.0f\n", $1, ($3 - $2) * 1000 }' <<<"${line:-000 0 0}"
  done
}

# latency_reasons: one line per sign production answers slowly or with errors.
latency_reasons() {
  local answers slowest bad baseline=""
  answers=$(probe "$probes")
  bad=$(awk '$1 == "000" || $1 >= 500 { print $1 }' <<<"$answers" | sort -u | tr '\n' ' ')
  [[ -z "$bad" ]] || echo "production answered ${bad% } at $prod_url"
  slowest=$(awk '$1 != "000" { if ($2 > m) m = $2 } END { print m + 0 }' <<<"$answers")
  if (( slowest > ${prod_max_ms%.*} )); then echo "production's slowest answer took ${slowest} ms, above ${prod_max_ms} ms"; fi
  if [[ -s "$state_dir/baseline-ms" ]]; then read -r baseline <"$state_dir/baseline-ms"; fi
  if [[ "$baseline" =~ ^[0-9]+$ ]] && (( baseline > 0 && slowest > 2 * baseline )); then
    echo "production's slowest answer took ${slowest} ms, more than twice its ${baseline} ms baseline tail"
  fi
}

# zone_nodes <context>: the nodes of the zone in the cluster.
zone_nodes() { kubectl --context "$1" get nodes -l "topology.kubernetes.io/zone=$zone" -o name; }

# each_zone_node <verb>: cordon or uncordon the zone's nodes in every cluster.
each_zone_node() {
  local context nodes failed=0
  for context in "${contexts[@]}"; do
    nodes=$(zone_nodes "$context") || { echo "host2-gate.sh: cannot list the nodes of $zone in $context" >&2; failed=1; continue; }
    [[ -n "$nodes" ]] || continue
    # shellcheck disable=SC2086
    kubectl --context "$context" "$1" $nodes >/dev/null || { echo "host2-gate.sh: cannot $1 the nodes of $zone in $context" >&2; failed=1; }
  done
  return "$failed"
}

# hold_cpus <cpus>: sets the CPUs of every staging node container on the zone host's engine,
# 0 for no limit.
hold_cpus() {
  local names name failed=0
  names=$(docker --host "$docker_host" ps --filter "name=$node_prefix" --format '{{.Names}}') ||
    { echo "host2-gate.sh: cannot list the node containers on $docker_host" >&2; return 1; }
  for name in $names; do
    [[ $name == "$node_prefix"* ]] || continue
    docker --host "$docker_host" update --cpus "$1" "$name" >/dev/null ||
      { echo "host2-gate.sh: cannot set the CPUs of $name to $1" >&2; failed=1; }
  done
  return "$failed"
}

drain_builds() {
  local node nodes
  nodes=$(zone_nodes "$drain_context") || { echo "host2-gate.sh: cannot list the nodes of $zone in $drain_context" >&2; return 1; }
  for node in $nodes; do
    kubectl --context "$drain_context" delete pods --all-namespaces -l "$drain_selector" \
      --field-selector "spec.nodeName=${node#node/}" --wait=false || return 1
  done
}

check() {
  load
  local reasons
  reasons=$( (pressure_reasons; latency_reasons) )
  if [[ -n "$reasons" ]]; then
    pressed=$((pressed + 1)) clear=0
    echo "host2-gate: holding the groups beyond the base:"
    sed 's/^/  /' <<<"$reasons"
    if [[ $gate == open ]]; then
      each_zone_node cordon && echo "host2-gate: cordoned the nodes of $zone in ${contexts[*]}"
      gate=cordoned
    elif [[ $gate == cordoned ]] && (( pressed > throttle_after )); then
      if hold_cpus "$throttle_cpus"; then
        echo "host2-gate: held the staging node containers on $docker_host to $throttle_cpus CPUs each after $throttle_after readings under pressure with the nodes cordoned"
        gate=throttled
      fi
    elif [[ $gate == throttled ]] && (( pressed > throttle_after + drain_after )); then
      if drain_builds; then
        echo "host2-gate: deleted the build pods on the nodes of $zone in $drain_context after $drain_after readings under pressure with the node containers held"
        # shellcheck disable=SC2086
        $alarm host2-gate-drained "staging builds on the zone host were deleted to protect production" "$reasons" ||
          echo "host2-gate.sh: the alarm for the drain was not raised" >&2
        gate=drained
      fi
    fi
    save
    return 1
  fi
  clear=$((clear + 1)) pressed=0
  if [[ $gate != open ]]; then
    if (( clear >= clear_after )) && release_zone; then
      echo "host2-gate: gave the node containers their CPUs back and uncordoned the nodes of $zone after $clear readings without pressure"
      gate=open
    else
      echo "host2-gate: no pressure for $clear of $clear_after readings; the nodes of $zone stay cordoned"
      save
      return 1
    fi
  fi
  save
}

baseline() {
  local tail
  tail=$(probe "$baseline_probes" | awk '$1 != "000" && $1 < 500 { print $2 }' | sort -n |
    awk '{ v[NR] = $1 } END { if (NR) { i = int(NR * 0.99); if (i < NR * 0.99) i++; print v[i] } }')
  [[ "$tail" =~ ^[0-9]+$ ]] || fail "production gave no good answer at $prod_url to take a baseline from"
  echo "$tail" >"$state_dir/baseline-ms"
  echo "host2-gate: production's baseline tail (99th percentile) is $tail ms ($baseline_probes requests to $prod_url)"
}

# release_zone: the node containers' CPUs back where they were held, then the nodes uncordoned.
release_zone() {
  if [[ $gate == throttled || $gate == drained ]]; then
    hold_cpus 0 || return 1
  fi
  each_zone_node uncordon
}

release() {
  load
  release_zone || exit 1
  gate=open pressed=0 clear=0
  save
  echo "host2-gate: released the nodes of $zone and opened the gate"
}

case "${1:-}" in
  check) check ;;
  baseline) baseline ;;
  release) release ;;
  *) fail "usage: host2-gate.sh check|baseline|release" ;;
esac
