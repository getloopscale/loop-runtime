#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Writes a kubeconfig for a cell's registry writer: the ServiceAccount
# loop-runtime-cell-registry-writer that the loop-runtime-admission-policies chart creates on
# every cell, and the only identity allowed to create the cell's delivery namespaces and
# write its EnvironmentRegistrations. The token is a bound token from the TokenRequest API,
# valid for 24 hours (TOKEN_DURATION); the tenant operator renews it at half its life
# (CellAwareRegistryWriterFactory) and the next run of this script issues a new one.
#
# Usage:
#   registry-writer-kubeconfig.sh <cell-id> <admin-kubeconfig-of-the-cell> <scoped-kubeconfig> <output-path>
#
# The token comes from the cell through the admin kubeconfig. The server and CA come from the
# scoped kubeconfig of the cell's ClusterCredential (scoped-kubeconfig.sh): the address the
# core cluster's pods reach the cell at, which the admin's may not be.
#
# The token is never printed: it goes from kubectl into the kubeconfig file, written with
# mode 600. The script prints the output path and nothing else on stdout.
#
# Revoking every token of a cell's writer: delete and recreate the ServiceAccount on the
# cell (its bound tokens die with it), then run the post-core phase of
# bootstrap-aws-clusters.sh, which calls this script again.
set -euo pipefail

USAGE="usage: $0 <cell-id> <admin-kubeconfig-of-the-cell> <scoped-kubeconfig> <output-path>"
CELL_ID="${1:?$USAGE}"
ADMIN_KUBECONFIG="${2:?$USAGE}"
SCOPED_KUBECONFIG="${3:?$USAGE}"
OUTPUT="${4:?$USAGE}"

SA_NAME="loop-runtime-cell-registry-writer"
NAMESPACE="loop-runtime-system"
TOKEN_DURATION="${TOKEN_DURATION:-24h}"

log() { printf '[registry-writer-kubeconfig] %s\n' "$*" >&2; }

export KUBECONFIG="$ADMIN_KUBECONFIG"

if ! kubectl -n "$NAMESPACE" get serviceaccount "$SA_NAME" >/dev/null 2>&1; then
  log "ERROR: $CELL_ID has no ServiceAccount $NAMESPACE/$SA_NAME; install the loop-runtime-admission-policies chart on the cell first"
  exit 1
fi

SERVER="$(kubectl --kubeconfig "$SCOPED_KUBECONFIG" config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
[[ -n "$SERVER" ]] || { log "ERROR: $SCOPED_KUBECONFIG names no server"; exit 1; }
CA_DATA="$(kubectl --kubeconfig "$SCOPED_KUBECONFIG" config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')"
[[ -n "$CA_DATA" ]] || { log "ERROR: $SCOPED_KUBECONFIG carries no certificate-authority-data"; exit 1; }

TOKEN="$(kubectl -n "$NAMESPACE" create token "$SA_NAME" --duration="$TOKEN_DURATION")"
[[ -n "$TOKEN" ]] || { log "ERROR: the TokenRequest for $NAMESPACE/$SA_NAME on $CELL_ID returned no token"; exit 1; }

umask 077
cat >"$OUTPUT" <<EOF
apiVersion: v1
kind: Config
current-context: ${CELL_ID}-registry-writer
clusters:
  - name: ${CELL_ID}
    cluster:
      server: ${SERVER}
      certificate-authority-data: ${CA_DATA}
contexts:
  - name: ${CELL_ID}-registry-writer
    context:
      cluster: ${CELL_ID}
      user: ${SA_NAME}
users:
  - name: ${SA_NAME}
    user:
      token: ${TOKEN}
EOF
chmod 600 "$OUTPUT"
log "registry writer kubeconfig for $CELL_ID written (token valid for $TOKEN_DURATION)"
echo "$OUTPUT"
