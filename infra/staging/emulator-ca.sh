#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# emulator-ca.sh <context> <CA file>: staging only. The emulator's Valkey presents a certificate
# of the emulator's authority, which the database proxy needs in its namespace to share its count
# of sessions per database (loop-runtime#354), and loop-runtime-api, whose replicas share their
# rate limit counts in that Valkey (loop-runtime#430). Written before the core sync.
# `emulator-ca.sh versions <context>` prints the resource versions of both ConfigMaps, the probe
# the deploy hands on-change.sh: one changed or removed outside the deploy is written again.
set -euo pipefail

maps=(loop-runtime-tenant-databases/loopdatabases-proxy-emulator-ca loop-runtime-system/loop-runtime-api-store-emulator-ca)

if [[ "${1:-}" == versions ]]; then
  context="${2:?usage: emulator-ca.sh versions <context>}"
  for map in "${maps[@]}"; do
    version="$(kubectl --context "$context" -n "${map%%/*}" get configmap "${map#*/}" -o 'jsonpath={.metadata.resourceVersion}')"
    printf '%s %s\n' "$map" "$version"
  done
  exit 0
fi

(( $# == 2 )) || { echo "usage: emulator-ca.sh <context> <CA file>" >&2; exit 2; }
context=$1 ca=$2
[[ -s "$ca" ]] || { echo "emulator-ca.sh: no CA at $ca" >&2; exit 1; }
kubectl --context "$context" create namespace loop-runtime-tenant-databases --dry-run=client -o yaml | kubectl --context "$context" apply -f - >/dev/null
for map in "${maps[@]}"; do
  kubectl --context "$context" -n "${map%%/*}" create configmap "${map#*/}" \
    --from-file=ca.pem="$ca" --dry-run=client -o yaml | kubectl --context "$context" apply -f - >/dev/null
done
