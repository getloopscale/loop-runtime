#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# clone-runner-installed-check.sh <build context> <environment file> [state values file]
#
# Runs after the build sync. clone-runner-check.sh proved, before the core sync, that the
# runner the environment pins unpacks the sources the API publishes; this proves that the
# clone templates installed on the build cluster run that runner, and that the release
# which installed them is deployed. A release that failed, or templates left with another
# runner, fail the deploy here instead of every build after it.
set -euo pipefail

context=${1:?usage: clone-runner-installed-check.sh <build context> <environment file> [state values file]}
env_file=${2:?usage: clone-runner-installed-check.sh <build context> <environment file> [state values file]}
state_values=${3:-}

log() { printf 'clone-runner-installed-check: %s\n' "$*" >&2; }
fail() { log "$*"; exit 1; }

image=$("$(dirname "$0")/clone-runner-image.sh" "$env_file" "$state_values")

status=$(helm --kube-context "$context" -n argo status loop-runtime-build-cwts -o json | jq -r '.info.status // ""')
[[ "$status" == deployed ]] || fail "the release argo/loop-runtime-build-cwts is '${status}', not deployed"

for cwt in loop-runtime-clone loop-runtime-cache-save loop-runtime-cache-restore; do
  images=$(kubectl --context "$context" get clusterworkflowtemplate "$cwt" -o json \
    | jq -r '[.. | objects | select(has("image")) | .image] | unique | join(" ")')
  [[ "$images" == "$image" ]] || fail "the ClusterWorkflowTemplate $cwt runs '${images}', not $image"
done
log "the clone templates on $context run $image"
