#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# on-change.sh <step> [inputs...] -- <command> [arguments...]: runs a deploy step only when
# what it reads changed since this host last ran it. The deploy of 915a7b197 spent about two
# of its twelve minutes in steps that found nothing to do: the journal cap of every node
# (51 s, "0 changed"), the monitoring CRDs on five clusters, the cluster kubeconfigs and
# ClusterCredentials, and the broker tokens with a restart of loop-runtime-api.
#
# Inputs, any number of each:
#   --file PATH      the file's name, without its directory, and its content (a missing file
#                    counts as an input too), so a file downloaded into a fresh temporary
#                    directory is the same input from one deploy to the next
#   --env NAME       the variable's value
#   --context CTX    the UID of the cluster's kube-system namespace, so a rebuilt cluster
#                    runs the step again
#   --probe COMMAND  the output of a shell command, such as the nodes a step configures
# This script is an input of every step. The step runs again when any of these holds:
#   - nothing is recorded for it;
#   - the hash of its inputs differs from the one recorded when it last succeeded;
#   - it last ran more than STAGING_RELEASE_MAX_AGE seconds ago (24 hours by default, as in
#     sync-changed.sh), so a change made outside the deploy lasts that long at most;
#   - an input cannot be read (a cluster's UID, a probe that fails).
# The record is written only after the command succeeds, with the inputs read again after it,
# and only the hash is written: a probe may print what a secret holds.
#
# STAGING_RELEASE_STATE names the directory sync-changed.sh records releases in; the steps
# go under its steps/. Unset, the step always runs and nothing is recorded: the 06:00
# rebuild (`task staging:up` in rebuild.sh) runs the platform task without it, so it applies
# every step, and the clusters it creates have new UIDs, so the next deploy runs each step
# that names one again. deploy.sh sets it.
set -euo pipefail

usage="usage: on-change.sh <step> [--file PATH|--env NAME|--context CTX|--probe COMMAND]... -- <command> [arguments...]"
(( $# >= 3 )) || { echo "$usage" >&2; exit 2; }
step="$1"
shift
[[ "$step" =~ ^[a-z0-9][a-z0-9-]*$ ]] || { echo "on-change: the step name '$step' is not lowercase words joined by hyphens" >&2; exit 2; }

log() { printf 'on-change: %s: %s\n' "$step" "$*" >&2; }

files=() envs=() contexts=() probes=()
while (( $# > 0 )) && [[ "$1" != -- ]]; do
  (( $# >= 2 )) || { echo "$usage" >&2; exit 2; }
  case "$1" in
    --file) files+=("$2") ;;
    --env) envs+=("$2") ;;
    --context) contexts+=("$2") ;;
    --probe) probes+=("$2") ;;
    *) echo "$usage" >&2; exit 2 ;;
  esac
  shift 2
done
if [[ "${1:-}" != -- ]] || (( $# < 2 )); then echo "$usage" >&2; exit 2; fi
shift

state="${STAGING_RELEASE_STATE:-}"
max_age="${STAGING_RELEASE_MAX_AGE:-86400}"
kubectl_bin="${ON_CHANGE_KUBECTL:-kubectl}"

[[ -n "$state" ]] || exec "$@"

fingerprint() {
  sha256sum "${BASH_SOURCE[0]}" | cut -d' ' -f1
  echo "step:$step"
  local f e c p uid out
  for f in "${files[@]}"; do
    if [[ -f "$f" ]]; then echo "file:${f##*/} $(sha256sum <"$f" | cut -d' ' -f1)"; else echo "missing:${f##*/}"; fi
  done
  for e in "${envs[@]}"; do
    echo "env:$e $(printf '%s' "${!e-}" | sha256sum | cut -d' ' -f1)"
  done
  for c in "${contexts[@]}"; do
    uid="$("$kubectl_bin" --context "$c" get namespace kube-system -o jsonpath='{.metadata.uid}' 2>/dev/null)" && [[ -n "$uid" ]] \
      || { echo "unreadable"; return 1; }
    echo "context:$c $uid"
  done
  for p in "${probes[@]}"; do
    out="$(bash -c "$p")" || { echo "unreadable"; return 1; }
    echo "probe:$p $(printf '%s' "$out" | sha256sum | cut -d' ' -f1)"
  done
}

record="$state/steps/$step.json"
reason=""
if ! inputs="$(fingerprint)"; then
  reason="an input cannot be read"
fi
hash="$(printf '%s\n' "$inputs" | sha256sum | cut -d' ' -f1)"
now="$(date +%s)"
if [[ -z "$reason" ]]; then
  if [[ ! -f "$record" ]]; then
    reason="no record"
  elif [[ "$(jq -r '.hash // ""' "$record" 2>/dev/null)" != "$hash" ]]; then
    reason="inputs changed"
  elif (( now - $(jq -r '.ran_at // 0' "$record" 2>/dev/null || echo 0) > max_age )); then
    reason="last ran more than ${max_age}s ago"
  fi
fi

if [[ -z "$reason" ]]; then
  log "inputs unchanged since $(date -u -d "@$(jq -r '.ran_at' "$record")" +%FT%TZ); not run"
  exit 0
fi

log "$reason; running"
"$@"
# The record holds the inputs as the step left them: a probe of what the step itself writes (a
# Secret's version, a ConfigMap's) reads the same on the next deploy, which then skips the step.
# An input still unreadable after the run records nothing, so the next deploy runs it again.
if ! inputs="$(fingerprint)"; then
  log "an input cannot be read after the run; not recorded"
  exit 0
fi
hash="$(printf '%s\n' "$inputs" | sha256sum | cut -d' ' -f1)"
mkdir -p "$state/steps"
jq -n --arg h "$hash" --argjson t "$now" '{hash: $h, ran_at: $t}' >"$record.tmp"
mv "$record.tmp" "$record"
