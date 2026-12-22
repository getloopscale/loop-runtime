#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# build-contract-drain.sh <build context>
#
# Runs before every sync of the build templates (loop-runtime-build-cwts). When the
# templates installed on the build cluster speak another contract than the chart's
# (runtime.getloopscale.com/build-contract, loop-runtime-build-cwts.contract), the API that
# runs now submits workflows the new templates cannot run, and the API that comes next
# submits workflows the old ones cannot run. So, before the templates change:
#
#   1. the chart's build-contract policy goes in, and refuses every new build workflow of
#      another contract than the chart's: the running API's submissions fail at once, with
#      a message that says to deploy again after the upgrade;
#   2. the script waits until no build workflow of another contract is still running,
#      since a running workflow reads each template again at every step.
#
# Only then may the templates change. A failure anywhere leaves the policy in place, so no
# build of the old contract starts until a sync completes. With the same contract on both
# sides nothing is applied and nothing waits. A build cluster with no build release has no
# template to replace.
#
# BUILD_CONTRACT_DRAIN_POLLS (default 180) and BUILD_CONTRACT_DRAIN_PAUSE_SECONDS (default
# 10) bound the wait: half an hour by default.
set -euo pipefail

context=${1:?usage: build-contract-drain.sh <build context>}
polls=${BUILD_CONTRACT_DRAIN_POLLS:-180}
pause=${BUILD_CONTRACT_DRAIN_PAUSE_SECONDS:-10}

log() { printf 'build-contract-drain: %s\n' "$*" >&2; }
fail() { log "$*"; exit 1; }

label=runtime.getloopscale.com/build-contract
chart=$(dirname "$0")/../../../charts/loop-runtime-build-cwts

present=$("$(dirname "$0")/build-release-present.sh" "$context") || fail "cannot tell whether $context has a build release"
if [[ "$present" == no ]]; then
  log "no build release on $context: no template to replace"
  exit 0
fi

want=$(helm template loop-runtime-build-cwts "$chart" -n argo --show-only templates/cwt-clone.yaml \
  | yq -r ".metadata.labels[\"$label\"] // \"\"")
[[ -n "$want" ]] || fail "the chart's clone template has no $label label"

# The templates before contracts were labelled speak contract 1. A release with no clone
# template left gets the policy too: nothing tells which contract its API speaks.
if installed=$(kubectl --context "$context" get clusterworkflowtemplate loop-runtime-clone -o json 2>&1); then
  have=$(printf '%s' "$installed" | jq -r --arg l "$label" '.metadata.labels[$l] // "1"')
elif [[ "$installed" == *NotFound* ]]; then
  have=none
else
  fail "cannot read the clone template on $context: $installed"
fi
if [[ "$have" == "$want" ]]; then
  log "the templates on $context already speak contract $want"
  exit 0
fi

log "the templates on $context speak contract $have and the chart $want: refusing build workflows of another contract before the templates change"
helm template loop-runtime-build-cwts "$chart" -n argo --show-only templates/build-contract-policy.yaml \
  | kubectl --context "$context" apply -f -
# The release adopts the policy on its next upgrade.
for kind in validatingadmissionpolicy validatingadmissionpolicybinding; do
  kubectl --context "$context" label "$kind" loop-runtime-build-contract app.kubernetes.io/managed-by=Helm --overwrite >/dev/null
  kubectl --context "$context" annotate "$kind" loop-runtime-build-contract \
    meta.helm.sh/release-name=loop-runtime-build-cwts meta.helm.sh/release-namespace=argo --overwrite >/dev/null
done

selector="runtime.getloopscale.com/build-id,$label!=$want,workflows.argoproj.io/completed!=true"
for ((i = 1; i <= polls; i++)); do
  running=$(kubectl --context "$context" -n argo get workflows -l "$selector" -o name)
  if [[ -z "$running" ]]; then
    log "no build of another contract runs on $context: the templates may change"
    exit 0
  fi
  log "waiting for $(printf '%s\n' "$running" | wc -l) build(s) of another contract ($i/$polls)"
  sleep "$pause"
done
fail "builds of another contract still run on $context: ${running//$'\n'/ }. New ones stay refused; run the sync again once they end"
