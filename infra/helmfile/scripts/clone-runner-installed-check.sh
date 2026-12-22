#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# clone-runner-installed-check.sh [--before-api] <build context> <environment file> [state values file]
#
# Proves that the clone templates installed on the build cluster are the ones the API
# about to run needs: their release is deployed, every template runs the runner the
# environment pins (clone-runner-check.sh proved that runner unpacks the sources the API
# publishes), and each of the three templates is, field for field, the one this chart
# renders with the values the release was installed with. Every route that
# moves loop-runtime-api runs it after syncing the templates and before the API: a
# template that did not install stops the route before the API moves, instead of every
# build after it.
#
# --before-api: a build cluster with no argo namespace has no build release yet, so no
# build can run against the API; only that answer passes without templates. Any other
# failure to read the cluster fails the check.
set -euo pipefail

usage='usage: clone-runner-installed-check.sh [--before-api] <build context> <environment file> [state values file]'
before_api=false
if [[ "${1:-}" == --before-api ]]; then
  before_api=true
  shift
fi
context=${1:?$usage}
env_file=${2:?$usage}
state_values=${3:-}

log() { printf 'clone-runner-installed-check: %s\n' "$*" >&2; }
fail() { log "$*"; exit 1; }

image=$("$(dirname "$0")/clone-runner-image.sh" "$env_file" "$state_values")

if [[ "$before_api" == true ]]; then
  present=$("$(dirname "$0")/build-release-present.sh" "$context") || fail "cannot tell whether $context has a build release"
  if [[ "$present" == no ]]; then
    log "no build release on $context yet: no build runs before the build sync, which checks the templates it installs"
    exit 0
  fi
fi

status=$(helm --kube-context "$context" -n argo status loop-runtime-build-cwts -o json | jq -r '.info.status // ""')
[[ "$status" == deployed ]] || fail "the release argo/loop-runtime-build-cwts is '${status}', not deployed"

for cwt in loop-runtime-clone loop-runtime-cache-save loop-runtime-cache-restore; do
  images=$(kubectl --context "$context" get clusterworkflowtemplate "$cwt" -o json \
    | jq -r '[.. | objects | select(has("image")) | .image] | unique | join(" ")')
  [[ "$images" == "$image" ]] || fail "the ClusterWorkflowTemplate $cwt runs '${images}', not $image"
done
# The three templates the API's workflows reference must be exactly what this chart renders
# with the values the release was installed with: the clone step's parameters, download,
# temporary path, bucket and source-unpack, the caches' mounts (subPath source) and every
# other field. A template edited in place, left by an older chart, or applied only in part
# differs somewhere in its spec.
chart=$(dirname "$0")/../../../charts/loop-runtime-build-cwts
values=$(mktemp)
trap 'rm -f "$values"' EXIT
helm --kube-context "$context" -n argo get values loop-runtime-build-cwts -o json | jq '. // {}' >"$values"
rendered=$(helm template loop-runtime-build-cwts "$chart" -n argo -f "$values" | yq -o json -I0 'select(.kind == "ClusterWorkflowTemplate")')
for cwt in loop-runtime-clone loop-runtime-cache-save loop-runtime-cache-restore; do
  want=$(printf '%s\n' "$rendered" | jq -cS --arg name "$cwt" 'select(.metadata.name == $name) | .spec')
  [[ -n "$want" ]] || fail "the chart renders no ClusterWorkflowTemplate $cwt"
  got=$(kubectl --context "$context" get clusterworkflowtemplate "$cwt" -o json | jq -cS '.spec')
  [[ "$got" == "$want" ]] || fail "the installed ClusterWorkflowTemplate $cwt is not the one the chart renders with the release's values: got ${got:-none}, want $want"
done
log "the clone templates on $context run $image and are the chart's"
