#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# traefik-crds.sh <cell context>...
#
# Installs the Traefik CRDs vendored in infra/helm/traefik-crds on each cell, as the release
# the cell helmfile installs (traefik-crds in kube-system), and stops the deploy while a
# cell's Middleware CRD does not know disableResponseBuffer.
#
# Why before the API: the API renders each app route's body cap with disableResponseBuffer
# (getloopscale/loop-runtime#678). A cell whose CRD predates Traefik v3.8.0 drops the field
# without an error, and the app's responses are buffered until they end. The tenant
# Applications sync by hand, with client-side apply, so the stored object keeps the dropped
# field until the app's next release, with nothing to notice it. The deploys sync core, and
# the API with it, before the cells; they run this first (taskfiles/staging.yml,
# infra/preprod/sync.sh).
#
# --take-ownership adopts the CRDs an older traefik chart installed from its crds/ directory.
#
# A cell whose deployed release holds exactly what the vendored chart renders, and whose CRD
# knows the field, is left alone. Upgrading it on every deploy moved the release's Helm
# revision, and infra/staging/sync-changed.sh then synced traefik-crds on both cells again in
# each deploy.
set -euo pipefail

log() { printf 'traefik-crds: %s\n' "$*" >&2; }

(( $# > 0 )) || { log "usage: $0 <cell context>..."; exit 2; }
chart="infra/helm/traefik-crds"
[[ -d "$chart" ]] || { log "run from the repository root: $chart is not here"; exit 2; }

rendered="$(helm template traefik-crds "$chart" --namespace kube-system)"

response_buffer_field() {
  kubectl --context "$1" get crd middlewares.traefik.io -o \
    'jsonpath={.spec.versions[?(@.name=="v1alpha1")].schema.openAPIV3Schema.properties.spec.properties.buffering.properties.disableResponseBuffer.type}'
}

for cell in "$@"; do
  status="$(bash infra/staging/retry.sh helm list --namespace kube-system --kube-context "$cell" \
    --filter '^traefik-crds$' --all -o json | jq -r '.[0].status // ""')"
  if [[ "$status" == deployed ]] \
    && [[ "$(bash infra/staging/retry.sh helm get manifest traefik-crds --namespace kube-system --kube-context "$cell")" == "$rendered" ]] \
    && [[ "$(response_buffer_field "$cell")" == boolean ]]; then
    log "$cell: the deployed release holds the vendored CRDs and the Middleware CRD knows disableResponseBuffer"
    continue
  fi
  bash infra/staging/retry.sh helm upgrade --install traefik-crds "$chart" --namespace kube-system \
    --kube-context "$cell" --take-ownership
  field="$(response_buffer_field "$cell")"
  if [[ "$field" != boolean ]]; then
    log "$cell: the Middleware CRD has no disableResponseBuffer after the install; the API would render body caps whose responses stay buffered. Not going on."
    exit 1
  fi
  log "$cell: the Middleware CRD knows disableResponseBuffer"
done
