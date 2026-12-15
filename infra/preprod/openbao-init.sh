#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# openbao-init.sh
#
# Initialises OpenBao on the secrets cluster of a real AWS environment and gives
# loop-runtime-api on core its credentials. Run it between the two phases of sync.sh.
#
#   1. `operator init` with recovery keys: the KMS seal unseals the vault by itself, now and
#      at every restart. What it returns goes straight to Secrets Manager
#      (OPENBAO_RECOVERY_SECRET), and is read back from there.
#   2. The openbao-init release: engines, auth mounts, policies.
#   3. The loop-runtime-api AppRole, whose two halves go to core with the pin of the vault's
#      certificate, and the address core reaches the vault at.
#   4. The root token is revoked and leaves Secrets Manager. The recovery keys stay: three of
#      the five make a new root token (`bao operator generate-root`).
#
# No token or key is printed, written to disk or passed as an argument: they travel on
# standard input. Idempotent: an interrupted run continues from the stored root token, and a
# finished vault only has its address on core refreshed.
#
# Needs kubectl contexts `core` and `secrets`, and credentials that may read and write the one
# secret. infra-live security/secrets-openbao-recovery creates it.
set -euo pipefail
set +x # a caller's xtrace would print what this script handles

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

ENVIRONMENT="${OPENBAO_ENVIRONMENT:-preprod}"
RECOVERY_SECRET="${OPENBAO_RECOVERY_SECRET:-loop-runtime/$ENVIRONMENT/openbao-recovery}"
NODE_PORT="${OPENBAO_NODE_PORT:-30200}"
TIMEOUT_SECONDS="${OPENBAO_TIMEOUT_SECONDS:-300}"
POLL_SECONDS="${OPENBAO_POLL_SECONDS:-3}"
: "${OPENBAO_AWS_KMS_KEY_ID:?the key of the seal (infra-live security/kms-openbao-unseal), which secrets.helmfile renders}"

log() { printf 'openbao-init: %s\n' "$*" >&2; }
die() { log "$*"; exit 1; }
vault_cluster() { kubectl --context secrets -n secrets-system "$@"; }
core() { kubectl --context core "$@"; }

# --- Secrets Manager. A value is written from standard input. ---
stored() { aws secretsmanager get-secret-value --secret-id "$RECOVERY_SECRET" --query SecretString --output text; }
store() { aws secretsmanager put-secret-value --secret-id "$RECOVERY_SECRET" --secret-string file:///dev/stdin >/dev/null; }
# field <name>: one field of the JSON on standard input, empty when it is not there.
field() { jq -rR --slurp --arg name "$1" '(fromjson? // {}) | if type == "object" then .[$name] // empty else empty end'; }

# --- The vault ---
status() {
  vault_cluster exec openbao-0 -c openbao -- env BAO_SKIP_VERIFY=true bao status -format=json 2>/dev/null || true
}
# The client runs inside the server's pod, so BAO_SKIP_VERIFY skips the check on loopback only.
as_root() {
  printf '%s\n' "$root_token" | vault_cluster exec -i openbao-0 -c openbao -- \
    sh -c 'read -r BAO_TOKEN; export BAO_TOKEN BAO_SKIP_VERIFY=true; exec bao "$@"' bao "$@"
}
# wait_status <jq filter> <what>: polls until the filter holds for `bao status`.
wait_status() {
  local deadline=$(( $(date +%s) + TIMEOUT_SECONDS ))
  until status | jq -e "$1" >/dev/null 2>&1; do
    (( $(date +%s) < deadline )) || die "$2 after ${TIMEOUT_SECONDS}s"
    sleep "$POLL_SECONDS"
  done
}

# apply_secret <kubectl function> <namespace> <name> <key>: the value is on standard input.
# Server-side, so no annotation keeps a second copy of it.
apply_secret() {
  jq -R --slurp --arg namespace "$2" --arg name "$3" --arg key "$4" \
    '{apiVersion: "v1", kind: "Secret", metadata: {name: $name, namespace: $namespace}, stringData: {($key): rtrimstr("\n")}}' |
    "$1" apply --server-side --force-conflicts --field-manager "openbao-init-$4" -f - >/dev/null
}

# Core's Service secrets-system/openbao has no selector: its EndpointSlice names the secrets
# cluster's nodes at the NodePort, under the name the vault's certificate carries.
publish_address() {
  local ips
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
  log "core reaches OpenBao at $ips, port $NODE_PORT"
}

wait_status 'has("initialized")' "OpenBao does not answer"
initialized="$(status | jq -r .initialized)"
# Read first, and on its own line: a secret that cannot be read must stop the run here.
secret="$(stored)" || die "cannot read $RECOVERY_SECRET: nothing was changed"
keys="$(field recovery_keys_b64 <<<"$secret")"

if [[ "$initialized" == true ]]; then
  [[ -n "$keys" ]] || die "the vault is initialised and $RECOVERY_SECRET holds no recovery keys: this script did not initialise it"
else
  [[ -z "$keys" ]] || die "the vault is new and $RECOVERY_SECRET holds the recovery keys of another one: its volume was lost or replaced. Restore a snapshot, or empty the secret to start over"
  status | jq -e .recovery_seal >/dev/null || die "the vault has no KMS seal: it would need unseal keys at every restart"
  # Proves the secret can be written before there is anything to lose.
  printf '{"state":"initialising"}' | store || die "cannot write $RECOVERY_SECRET: the vault was not initialised"

  init="$(vault_cluster exec openbao-0 -c openbao -- env BAO_SKIP_VERIFY=true \
    bao operator init -recovery-shares=5 -recovery-threshold=3 -format=json)"
  for attempt in 1 2 3 4 5; do
    jq -c '{recovery_keys_b64, recovery_keys_threshold, root_token}' <<<"$init" | store && break
    (( attempt < 5 )) || die "the recovery keys could not be stored and are lost. The vault is still empty: delete the claim data-openbao-0 and the pod openbao-0, then run this again"
    sleep "$POLL_SECONDS"
  done
  unset init
  secret="$(stored)" || die "the recovery keys were written to $RECOVERY_SECRET and cannot be read back; run this again"
  log "initialised; the recovery keys are in $RECOVERY_SECRET"
fi

wait_status '.sealed == false' "the KMS seal did not unseal the vault"

root_token="$(field root_token <<<"$secret")"
if [[ -z "$root_token" ]]; then
  halves="$(core -n loop-runtime-system get secret loop-runtime-openbao-approle \
    -o 'go-template={{if .data.OPENBAO_VAULT_ROLE_ID}}role {{end}}{{if .data.OPENBAO_VAULT_SECRET_ID}}secret{{end}}' 2>/dev/null || true)"
  [[ "$halves" == "role secret" ]] || die "the vault is set up, and core lacks its AppRole. Make a root token from three recovery keys (bao operator generate-root), then write it to $RECOVERY_SECRET as root_token and run this again"
  publish_address
  log "already set up"
  exit 0
fi

# The openbao-init job reads the token from this Secret. It is gone again below.
printf '%s' "$root_token" | apply_secret vault_cluster secrets-system openbao-init-token BAO_TOKEN
helmfile -f infra/helmfile/secrets.helmfile.yaml.gotmpl -e "$ENVIRONMENT" --kube-context secrets \
  --selector name=openbao-init sync

# The snapshot agent logs in through this mount. With the host alone, OpenBao reviews a pod's
# token against its own cluster with its own service account.
as_root write auth/kubernetes/config kubernetes_host=https://kubernetes.default.svc:443 >/dev/null

if ! as_root auth list -format=json | jq -e 'has("approle/")' >/dev/null; then
  as_root auth enable approle >/dev/null
fi
as_root write auth/approle/role/loop-runtime-api token_policies=loop-runtime-api token_ttl=24h token_max_ttl=72h >/dev/null

core create namespace loop-runtime-system --dry-run=client -o yaml | core apply -f - >/dev/null
as_root read -field=role_id auth/approle/role/loop-runtime-api/role-id |
  apply_secret core loop-runtime-system loop-runtime-openbao-approle OPENBAO_VAULT_ROLE_ID
as_root write -f -field=secret_id auth/approle/role/loop-runtime-api/secret-id |
  apply_secret core loop-runtime-system loop-runtime-openbao-approle OPENBAO_VAULT_SECRET_ID

# The SHA-256 of the certificate's public key, in hexadecimal, which loop-runtime-api checks.
vault_cluster get secret openbao-tls -o 'jsonpath={.data.tls\.crt}' | base64 -d |
  openssl x509 -pubkey -noout | openssl pkey -pubin -outform DER | openssl dgst -sha256 -r | cut -d' ' -f1 |
  apply_secret core loop-runtime-system openbao-spki-pin OPENBAO_SPKI_PIN_SHA256
publish_address

# Last, so an interrupted run still finds the token and continues.
as_root token revoke -self >/dev/null
vault_cluster delete secret openbao-init-token --ignore-not-found >/dev/null
jq -c 'del(.root_token)' <<<"$secret" | store || die "the root token is revoked, and $RECOVERY_SECRET still holds it: remove the field root_token"
log "set up; the root token is revoked"
