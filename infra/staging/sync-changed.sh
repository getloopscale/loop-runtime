#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# sync-changed.sh helmfile <arguments...> sync --skip-refresh: that sync, through
# infra/staging/retry.sh, of the releases whose inputs changed since this host last synced them.
# Every deploy synced all 116 releases of staging, about six of its ten minutes, when a commit
# changed one image (deploy logs of 2026-12-28 and 29).
#
# A release's inputs are its entry in `helmfile build --embed-values` (chart, version, every
# value after templating, hooks, needs, labels), the helmfile defaults and repositories, the
# tracked files of a local chart and of the local charts it depends on, the helm and helmfile
# versions and this script. They are hashed, and the hash is never written with what it hashes:
# the values hold secrets. A release is synced again when any of these holds:
#   - its hash differs from the one recorded when this host last synced it;
#   - its Helm revision is not the one recorded then, so something else upgraded or rolled it
#     back (infra/staging/dev-loop.sh does both);
#   - Helm does not report it deployed;
#   - it was last synced more than STAGING_RELEASE_MAX_AGE seconds ago (24 hours by default), so
#     a change made with kubectl outside Helm lasts that long at most. The nightly rebuild syncs
#     every release each day; with six hours, the first deploy six hours after the one that
#     followed the rebuild synced every release again (5c14bdd, 2026-12-30: 90 of 115 for
#     their age alone);
#   - nothing is recorded for it on that cluster. The record is kept per cluster, by the UID of
#     its kube-system namespace, so a rebuilt cluster starts with none.
# Anything that cannot be read (the build, a cluster's UID, Helm's list) syncs every release the
# arguments select, as before this script.
#
# STAGING_RELEASE_STATE names the directory of the records. Unset, every release is synced: the
# rebuild (rebuild.sh) runs the platform task without it, and so stays a full sync. deploy.sh
# sets it.
set -euo pipefail

usage="usage: sync-changed.sh helmfile <arguments...> sync --skip-refresh"
(( $# >= 3 )) && [[ "$1" == helmfile && "${*: -2:1}" == sync && "${*: -1}" == --skip-refresh ]] \
  || { echo "$usage" >&2; exit 2; }
shift
set -- "${@:1:$#-2}"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
retry="${SYNC_CHANGED_RETRY:-bash $here/retry.sh}"
helmfile_bin="${SYNC_CHANGED_HELMFILE:-helmfile}"
helm_bin="${SYNC_CHANGED_HELM:-helm}"
kubectl_bin="${SYNC_CHANGED_KUBECTL:-kubectl}"
max_age="${STAGING_RELEASE_MAX_AGE:-86400}"
state="${STAGING_RELEASE_STATE:-}"

log() { printf 'sync-changed: %s\n' "$*" >&2; }

# full_sync <why> <helmfile arguments...>: the sync of every release the arguments select.
full_sync() {
  [[ -z "$1" ]] || log "$1; syncing every selected release"
  shift
  # shellcheck disable=SC2086 # $retry is a command and its arguments
  exec $retry "$helmfile_bin" "$@" sync --skip-refresh
}

[[ -n "$state" ]] || full_sync "" "$@"

# The arguments without their selectors: the releases to sync are named below, and each was
# selected by them. The helmfile file and the context the arguments name, if any.
args=("$@")
base=()
helmfile_file=""
context_arg=""
for (( i = 0; i < ${#args[@]}; i++ )); do
  case "${args[i]}" in
    --selector|-l) (( i++ )) || true ;;
    --selector=*) ;;
    -f|--file) helmfile_file="${args[i+1]:-}"; base+=("${args[i]}" "${args[i+1]:-}"); (( i++ )) || true ;;
    --file=*) helmfile_file="${args[i]#--file=}"; base+=("${args[i]}") ;;
    --kube-context) context_arg="${args[i+1]:-}"; base+=("${args[i]}" "${args[i+1]:-}"); (( i++ )) || true ;;
    --kube-context=*) context_arg="${args[i]#--kube-context=}"; base+=("${args[i]}") ;;
    *) base+=("${args[i]}") ;;
  esac
done
[[ -n "$helmfile_file" ]] || full_sync "no -f in the arguments" "$@"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
chmod 700 "$work"

if ! "$helmfile_bin" "${args[@]}" build --embed-values >"$work/build.yaml" 2>"$work/build.err"; then
  full_sync "helmfile build failed ($(tail -n 1 "$work/build.err"))" "$@"
fi
count="$(yq '.releases | length' "$work/build.yaml")" || full_sync "the build is not YAML" "$@"
if [[ "$count" == 0 ]]; then
  log "$helmfile_file: no release selected; nothing to sync"
  exit 0
fi

# The tracked files of a local chart and, recursively, of every file:// chart it depends on.
chart_digest() {
  local dir="$1" dep
  [[ -d "$dir" ]] || { echo "missing:$dir"; return; }
  echo "chart:$dir"
  (cd "$dir" && git ls-files -z . | sort -z | xargs -0 -r sha256sum)
  [[ -f "$dir/Chart.yaml" ]] || return 0
  while IFS= read -r dep; do
    [[ -n "$dep" ]] && chart_digest "$(cd "$dir" && cd "${dep#file://}" 2>/dev/null && pwd || echo "$dir/${dep#file://}")"
  done < <(yq -r '.dependencies[]?.repository // "" | select(test("^file://"))' "$dir/Chart.yaml")
}

helmfile_dir="$(cd "$(dirname "$helmfile_file")" && pwd)"
salt="$(
  {
    sha256sum "${BASH_SOURCE[0]}"
    "$helmfile_bin" --version
    "$helm_bin" version --short
    yq '.helmDefaults' "$work/build.yaml"
    yq '.repositories' "$work/build.yaml"
  } | sha256sum | cut -d' ' -f1
)"

# One line per release: key (context/namespace/name), hash, context, name, namespace, and
# whether the environment installs it (installed: false turns a release off).
yq -o json '.releases' "$work/build.yaml" | jq -c '.[]' >"$work/specs" || full_sync "the build is not YAML" "$@"
: >"$work/releases"
while IFS= read -r spec; do
  name="$(jq -r '.name' <<<"$spec")"
  namespace="$(jq -r '.namespace // "default"' <<<"$spec")"
  context="${context_arg:-$(jq -r '.kubeContext // ""' <<<"$spec")}"
  [[ -n "$context" ]] || context="$(yq -r '.helmDefaults.kubeContext // ""' "$work/build.yaml")"
  [[ -n "$context" ]] || full_sync "release $name names no kube context" "$@"
  chart="$(jq -r '.chart // ""' <<<"$spec")"
  hash="$(
    {
      echo "$salt"
      jq -cS . <<<"$spec"
      case "$chart" in
        ./*|../*|/*) chart_digest "$(cd "$helmfile_dir" && cd "$chart" 2>/dev/null && pwd || echo "$helmfile_dir/$chart")" ;;
      esac
    } | sha256sum | cut -d' ' -f1
  )"
  installed="$(jq -r 'if .installed == false then "false" else "true" end' <<<"$spec")"
  printf '%s/%s/%s %s %s %s %s %s\n' "$context" "$namespace" "$name" "$hash" "$context" "$name" "$namespace" "$installed" >>"$work/releases"
done <"$work/specs"

# Each cluster's UID and what Helm reports on it.
declare -A uid
mapfile -t contexts < <(cut -d' ' -f3 "$work/releases" | sort -u)
for context in "${contexts[@]}"; do
  uid[$context]="$("$kubectl_bin" --context "$context" get namespace kube-system -o jsonpath='{.metadata.uid}' 2>/dev/null)" \
    && [[ -n "${uid[$context]}" ]] || full_sync "cannot read the UID of cluster $context" "$@"
  "$helm_bin" list --all-namespaces --all --max 100000 --kube-context "$context" -o json >"$work/helm-$context.json" 2>/dev/null \
    || full_sync "cannot list the Helm releases of $context" "$@"
done

now="$(date +%s)"
selectors=()
changed=()
while read -r key hash context name namespace installed; do
  record="$state/${uid[$context]}.json"
  recorded='{}'
  [[ -f "$record" ]] && recorded="$(jq -c --arg k "$key" '.[$k] // {}' "$record" 2>/dev/null || echo '{}')"
  helm_entry="$(jq -c --arg n "$name" --arg ns "$namespace" '[.[] | select(.name == $n and .namespace == $ns)][0] // {}' "$work/helm-$context.json")"
  reason=""
  if [[ "$installed" == false && "$helm_entry" == '{}' ]]; then
    # Turned off and not on the cluster: as the build asks, with nothing for a sync to do. A
    # release turned off while Helm still runs it changed its inputs and syncs, so helmfile
    # removes it.
    continue
  elif [[ "$(jq -r '.hash // ""' <<<"$recorded")" == "" ]]; then
    reason="no record"
  elif [[ "$(jq -r '.hash' <<<"$recorded")" != "$hash" ]]; then
    reason="inputs changed"
  elif [[ "$(jq -r '.status // ""' <<<"$helm_entry")" != "deployed" ]]; then
    reason="Helm reports it $(jq -r '.status // "absent"' <<<"$helm_entry")"
  elif [[ "$(jq -r '.revision // ""' <<<"$helm_entry")" != "$(jq -r '.revision // ""' <<<"$recorded")" ]]; then
    reason="revision $(jq -r '.revision' <<<"$helm_entry") is not the synced $(jq -r '.revision // ""' <<<"$recorded")"
  elif (( now - $(jq -r '.synced_at // 0' <<<"$recorded") > max_age )); then
    reason="last synced more than ${max_age}s ago"
  fi
  if [[ -n "$reason" ]]; then
    log "$key: $reason"
    selectors+=(--selector "name=$name,namespace=$namespace")
    changed+=("$key $hash $context $name $namespace")
  fi
done <"$work/releases"

if (( ${#changed[@]} == 0 )); then
  log "$helmfile_file: all $count releases unchanged; nothing synced"
  exit 0
fi
log "$helmfile_file: syncing ${#changed[@]} of $count releases"
# shellcheck disable=SC2086 # $retry is a command and its arguments
$retry "$helmfile_bin" "${base[@]}" "${selectors[@]}" sync --skip-refresh

# Recorded only after the sync succeeded, with the revision Helm reports now.
mkdir -p "$state"
for context in "${!uid[@]}"; do
  "$helm_bin" list --all-namespaces --all --max 100000 --kube-context "$context" -o json >"$work/after-$context.json"
done
for line in "${changed[@]}"; do
  read -r key hash context name namespace <<<"$line"
  revision="$(jq -r --arg n "$name" --arg ns "$namespace" '[.[] | select(.name == $n and .namespace == $ns)][0].revision // ""' "$work/after-$context.json")"
  record="$state/${uid[$context]}.json"
  [[ -f "$record" ]] || echo '{}' >"$record"
  jq --arg k "$key" --arg h "$hash" --arg r "$revision" --argjson t "$now" \
    '.[$k] = {hash: $h, revision: $r, synced_at: $t}' "$record" >"$record.tmp"
  mv "$record.tmp" "$record"
done
