#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# tenant-signing-pubkey.sh <cell-context>...
#
# Copies the public half of the key the build signs tenant images with, and only that, from
# the build cluster's Secret argo/cosign-signing-key into each cell as the Secret
# cosign-system/tenant-signing-pubkey, which the cells' ClusterImagePolicy verifies tenant
# images against (#56). The private key and its password never leave the build cluster.
# A rebuild can create the key again, so this runs with every deploy, before the cells sync.
set -euo pipefail

BUILD_CONTEXT="${STAGING_BUILD_CONTEXT:-build}"
NAMESPACE=cosign-system
NAME=tenant-signing-pubkey

log() { printf '[tenant-signing-pubkey] %s\n' "$*" >&2; }
fail() { log "error: $*"; exit 1; }

[ "$#" -gt 0 ] || fail "usage: $0 <cell-context>..."

pub="$(kubectl --context "$BUILD_CONTEXT" -n argo get secret cosign-signing-key -o jsonpath='{.data.cosign\.pub}')"
[ -n "$pub" ] || fail "argo/cosign-signing-key in $BUILD_CONTEXT has no cosign.pub"
pem="$(printf '%s' "$pub" | base64 -d)"
case "$pem" in
  "-----BEGIN PUBLIC KEY-----"*) ;;
  *) fail "cosign.pub in $BUILD_CONTEXT is not a PEM public key" ;;
esac

for cell in "$@"; do
  kubectl --context "$cell" create namespace "$NAMESPACE" --dry-run=client -o yaml | kubectl --context "$cell" apply -f - >/dev/null
  kubectl --context "$cell" -n "$NAMESPACE" create secret generic "$NAME" --from-literal=cosign.pub="$pem" \
    --dry-run=client -o yaml | kubectl --context "$cell" apply -f - >/dev/null
  log "$cell: $NAMESPACE/$NAME holds the build's public key"
done
