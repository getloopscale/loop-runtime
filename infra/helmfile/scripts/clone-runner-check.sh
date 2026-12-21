#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# clone-runner-check.sh <build context> <environment file> [state values file]
#
# Runs the clone runner the environment pins once with `source-unpack --self-check`, on the
# build cluster, before an install moves anything. The API publishes sources that only a
# runner with source-unpack can open, and the core sync, which upgrades the API, runs before
# the build sync, whose release hook (charts/loop-runtime-build-cwts, runner-check-hook.yaml)
# would refuse that runner only after the API had moved. This runs the hook's own Job, with
# the image the build helmfile would select: the registry of the environment and the tag of
# the state values file (the pins a staging deploy layers over the environment) or else of
# the environment.
#
# A build cluster with no argo namespace has no build release yet: nothing in place depends
# on the runner, and the release hook checks it on that first install. Only that answer
# counts as absent; any other failure to read the cluster, another NotFound included, fails
# the check.
set -euo pipefail

context=${1:?usage: clone-runner-check.sh <build context> <environment file> [state values file]}
env_file=${2:?usage: clone-runner-check.sh <build context> <environment file> [state values file]}
state_values=${3:-}
attempts=${CLONE_RUNNER_CHECK_ATTEMPTS:-72}
job=loop-runtime-clone-runner-check

log() { printf 'clone-runner-check: %s\n' "$*" >&2; }
fail() { log "$*"; exit 1; }

registry=$(yq -r '.platformImages.registry // ""' "$env_file")
tag=$(yq -r '.platformImages.tags["loopruntime-clone-runner"] // ""' "$env_file")
if [[ -n "$state_values" ]]; then
  pinned=$(yq -r '.platformImages.tags["loopruntime-clone-runner"] // ""' "$state_values")
  [[ -z "$pinned" ]] || tag=$pinned
fi
[[ -n "$registry" && -n "$tag" ]] || fail "$env_file pins no loopruntime-clone-runner image"
image="${registry}loopruntime-clone-runner:${tag}"

if ! out=$(kubectl --context "$context" get namespace argo -o name 2>&1); then
  if [[ "$out" == *'namespaces "argo" not found'* ]]; then
    log "no build release on $context yet; its release hook checks $image"
    exit 0
  fi
  fail "cannot read the build cluster $context: $out"
fi

manifest=$(helm template clone-runner-check charts/loop-runtime-build-cwts \
  --show-only templates/runner-check-hook.yaml --set-string "images.cloneRunner=$image")
kubectl --context "$context" -n argo delete job "$job" --ignore-not-found --wait >/dev/null
printf '%s\n' "$manifest" | kubectl --context "$context" apply -f - >/dev/null
log "checking $image on $context"

for (( attempt = 1; attempt <= attempts; attempt++ )); do
  state=$(kubectl --context "$context" -n argo get job "$job" \
    -o jsonpath='{.status.conditions[?(@.status=="True")].type}')
  case " $state " in
    *" Complete "*)
      kubectl --context "$context" -n argo delete job "$job" --ignore-not-found >/dev/null
      log "$image unpacks sources"
      exit 0
      ;;
    *" Failed "*)
      kubectl --context "$context" -n argo logs "job/$job" --all-containers >&2 || log "the check left no logs"
      fail "$image cannot unpack sources: pin a runner with source-unpack before the platform moves"
      ;;
  esac
  sleep 5
done
fail "the check of $image did not finish after $attempts polls"
