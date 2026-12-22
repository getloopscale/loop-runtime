#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# clone-runner-installed-check.sh [--before-api] <build context> <environment file> [state values file]
#
# Proves that the clone templates installed on the build cluster are the ones the API
# about to run needs: their release is deployed, every template runs the runner the
# environment pins (clone-runner-check.sh proved that runner unpacks the sources the API
# publishes), and the clone step takes the API's parameters, runs source-unpack on them
# and mounts the workspace where the chart does. That contract is read from the chart
# itself, rendered with the pinned runner, so a template left by an older release with
# the right image and another command, parameters or mount fails here. Every route that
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
# The clone step's contract with the API: the parameters it takes, the shell it runs,
# the script lines that read those parameters or run source-unpack, and its mounts.
contract='.spec.templates[] | select(.name == "clone-repo")
  | {parameters: [.inputs.parameters[]?.name], shell: .container.command[0:2],
     steps: ((.container.command[2] // "") | split("\n") | map(gsub("^\\s+|\\s+$"; ""))
       | map(select((startswith("#") | not) and test("inputs\\.parameters|source-unpack")))),
     mounts: .container.volumeMounts}'
chart=$(dirname "$0")/../../../charts/loop-runtime-build-cwts
want=$(helm template clone-runner-installed-check "$chart" --show-only templates/cwt-clone.yaml \
  --set-string "images.cloneRunner=$image" | yq -o json | jq -cS "$contract")
[[ -n "$want" && "$want" != null ]] || fail "the chart renders no clone-repo template"
got=$(kubectl --context "$context" get clusterworkflowtemplate loop-runtime-clone -o json | jq -cS "$contract")
[[ "$got" == "$want" ]] || fail "the installed clone step does not take and unpack the sources as the chart does: got ${got:-none}, want $want"
log "the clone templates on $context run $image and the chart's clone step"
