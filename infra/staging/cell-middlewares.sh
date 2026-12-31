#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# cell-middlewares.sh <environment values file> <cell context>...
#
# Applies the cells' Traefik middlewares (infra/helm/traefik/render-middlewares.sh) before the
# cell sync. The websecure entry point of a cell puts traefik/rate-limit in front of every
# route (infra/helm/traefik/values-cell.yaml), and Traefik disables every route of an entry
# point whose middleware does not exist: a router that starts before the middleware serves no
# app. The Middleware CRD is installed first (traefik-crds.sh); the namespace may not exist yet
# on a rebuild, so it is created here, and the traefik release installs into it.
set -euo pipefail

log() { printf 'cell-middlewares: %s\n' "$*" >&2; }

# `cell-middlewares.sh versions <cell context>...`: each cell's traefik middlewares with their
# resource versions, failing when rate-limit is missing. The deploy hands it to on-change.sh as a
# probe, so a middleware changed or removed outside the deploy is applied again.
if [[ "${1:-}" == versions ]]; then
  shift
  (( $# > 0 )) || { log "usage: $0 versions <cell context>..."; exit 2; }
  for cell in "$@"; do
    kubectl --context "$cell" -n traefik get middleware rate-limit -o name >/dev/null
    versions="$(kubectl --context "$cell" -n traefik get middleware \
      -o 'jsonpath={range .items[*]}{.metadata.name}={.metadata.resourceVersion} {end}')"
    printf '%s %s\n' "$cell" "$versions"
  done
  exit 0
fi

(( $# > 1 )) || { log "usage: $0 <environment values file> <cell context>..."; exit 2; }
env_file=$1
shift
[[ -r "$env_file" ]] || { log "cannot read $env_file"; exit 2; }

for cell in "$@"; do
  kubectl --context "$cell" create namespace traefik --dry-run=client -o yaml | kubectl --context "$cell" apply -f - >/dev/null
  bash infra/helm/traefik/render-middlewares.sh "$env_file" | kubectl --context "$cell" apply -f -
  kubectl --context "$cell" -n traefik get middleware rate-limit >/dev/null || {
    log "$cell: traefik/rate-limit is missing after the apply; the cell's routes would be disabled. Not going on."
    exit 1
  }
  log "$cell: traefik/rate-limit is in place"
done
