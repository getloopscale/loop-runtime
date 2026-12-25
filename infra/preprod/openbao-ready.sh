#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# openbao-ready.sh
#
# Fails unless OpenBao is initialised and unsealed and core holds loop-runtime-api's AppRole,
# and then tells core where the vault is. `install.sh platform` runs it before it changes
# anything. It handles no secret: openbao-init.sh does that, once per stack.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
NODE_PORT="${OPENBAO_NODE_PORT:-30200}"
# shellcheck source=infra/preprod/openbao-lib.sh
source infra/preprod/openbao-lib.sh

log() { printf 'openbao-ready: %s\n' "$*" >&2; }
next="Dispatch preprod-clusters with the action openbao-init, then this again"

vault_cluster get pod openbao-0 >/dev/null || die "OpenBao is not installed, or its cluster does not answer. $next"
wait_status 'has("initialized")' "OpenBao does not answer"
status | jq -e .initialized >/dev/null || die "OpenBao is not initialised. $next"
wait_status '.sealed == false' "the KMS seal did not unseal the vault"
halves="$(approle_halves)" || die "core does not answer"
[[ "$halves" == "role secret" ]] ||
  die "core lacks loop-runtime-api's AppRole: the initialisation stopped halfway. Dispatch preprod-clusters with the action openbao-init and recreate_vault, then this again"

# Core's Service secrets-system/openbao has no selector: its EndpointSlice names the secrets
# cluster's nodes at the NodePort, under the name the vault's certificate carries. On every run,
# because the nodes' addresses change.
ips="$(vault_cluster get nodes -o json | jq -c '[.items[].status.addresses[] | select(.type == "InternalIP") | .address]')"
[[ "$ips" != "[]" ]] || die "the secrets cluster has no node"
jq -n --argjson ips "$ips" --argjson port "$NODE_PORT" '{apiVersion: "v1", kind: "List", items: [
  {apiVersion: "v1", kind: "Namespace", metadata: {name: "secrets-system"}},
  {apiVersion: "v1", kind: "Service", metadata: {name: "openbao", namespace: "secrets-system"},
   spec: {ports: [{name: "https", port: 8200, targetPort: $port, protocol: "TCP"}]}},
  {apiVersion: "discovery.k8s.io/v1", kind: "EndpointSlice",
   metadata: {name: "openbao-secrets-cluster", namespace: "secrets-system", labels: {"kubernetes.io/service-name": "openbao"}},
   addressType: "IPv4", ports: [{name: "https", port: $port, protocol: "TCP"}],
   endpoints: [$ips[] | {addresses: [.], conditions: {ready: true}}]}]}' |
  core apply -f - >/dev/null
log "initialised and unsealed; core reaches it at $ips, port $NODE_PORT"
