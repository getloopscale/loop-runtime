#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# openbao-init.sh [--recreate-vault]
#
# Initialises OpenBao on the secrets cluster of a real AWS environment, once per stack, and gives
# loop-runtime-api on core its credentials. It comes after `install.sh openbao`, and no other
# script calls it: getloopscale/infra-live's preprod-clusters.yml runs it by itself (action
# openbao-init), with credentials that may write the recovery keys and not read them.
#
#   1. `operator init` with recovery keys: the KMS seal unseals the vault by itself, now and at
#      every restart. The keys go straight to Secrets Manager (OPENBAO_RECOVERY_SECRET), over
#      those of a vault that stood there before, and are never read back. Three of
#      the five make a new root token (infra/scripts/openbao/root-token-from-recovery-keys.sh).
#   2. The openbao-init release: engines, auth mounts, policies.
#   3. The loop-runtime-api AppRole, whose two halves go to core with the pin of the vault's
#      certificate.
#   4. The root token is revoked. It never leaves this process but for the Secret the release
#      reads, which goes too. A run that fails revokes it as well.
#
# No token or key is printed, written to disk or passed as an argument: they travel on standard
# input.
#
# An initialised vault is refused. A run that stopped after step 1 left one that nobody can
# finish, and that is still empty: --recreate-vault deletes its volume and starts over. It
# refuses once core holds the AppRole, which is when the platform may have secrets in the vault.
#
# Needs kubectl contexts `core` and `secrets`, and credentials that may write the one secret.
# infra-live security/secrets-openbao-recovery creates it.
set -euo pipefail
set +x # a caller's xtrace would print what this script handles

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

recreate=false
case "${1:-}" in
  --recreate-vault) recreate=true ;;
  "") ;;
  *) echo "usage: $0 [--recreate-vault]" >&2; exit 2 ;;
esac

ENVIRONMENT="${OPENBAO_ENVIRONMENT:-preprod}"
RECOVERY_SECRET="${OPENBAO_RECOVERY_SECRET:-loop-runtime/$ENVIRONMENT/openbao-recovery}"
: "${OPENBAO_AWS_KMS_KEY_ID:?the key of the seal (infra-live security/kms-openbao-unseal), which secrets.helmfile renders}"
# shellcheck source=infra/preprod/openbao-lib.sh
source infra/preprod/openbao-lib.sh

log() { printf 'openbao-init: %s\n' "$*" >&2; }
start_over="The vault is still empty: start over with --recreate-vault (preprod-clusters, action openbao-init, recreate_vault)"

# The value is on standard input. Stored means that the version Secrets Manager answered with is
# the current one; the value is not read back to check.
store() {
  local version
  version="$(aws secretsmanager put-secret-value --secret-id "$RECOVERY_SECRET" --secret-string file:///dev/stdin \
    --query VersionId --output text)" && [[ -n "$version" ]] || return 1
  aws secretsmanager describe-secret --secret-id "$RECOVERY_SECRET" --output json |
    jq -e --arg version "$version" '.VersionIdsToStages[$version] // [] | index("AWSCURRENT") != null' >/dev/null
}
# The client runs inside the server's pod, so BAO_SKIP_VERIFY skips the check on loopback only.
as_root() {
  printf '%s\n' "$root_token" | vault_cluster exec -i openbao-0 -c openbao -- \
    sh -c 'read -r BAO_TOKEN; export BAO_TOKEN BAO_SKIP_VERIFY=true; exec bao "$@"' bao "$@"
}
# apply_secret <kubectl function> <namespace> <name> <key>: the value is on standard input.
# Server-side, so no annotation keeps a second copy of it.
apply_secret() {
  jq -R --slurp --arg namespace "$2" --arg name "$3" --arg key "$4" \
    '{apiVersion: "v1", kind: "Secret", metadata: {name: $name, namespace: $namespace}, stringData: {($key): rtrimstr("\n")}}' |
    "$1" apply --server-side --force-conflicts --field-manager "openbao-init-$4" -f - >/dev/null
}
drop_root_token() {
  as_root token revoke -self >/dev/null && root_token="" || return 1
  vault_cluster delete secret openbao-init-token --ignore-not-found >/dev/null
}

wait_status 'has("initialized")' "OpenBao does not answer"
if [[ "$(status | jq -r .initialized)" == true ]]; then
  $recreate || die "the vault is already initialised. If an earlier run stopped halfway, start over with --recreate-vault (preprod-clusters, action openbao-init, recreate_vault)"
  halves="$(approle_halves)" || die "core does not answer: the vault was not touched"
  [[ "$halves" != "role secret" ]] || die "refused: core holds the vault's AppRole, so the platform may have secrets in it"
  log "deleting the volume of the vault"
  # Scaled down first: a running pod holds its claim.
  vault_cluster scale statefulset/openbao --replicas=0 >/dev/null
  vault_cluster wait --for=delete pod/openbao-0 --timeout=180s >/dev/null
  vault_cluster delete persistentvolumeclaim data-openbao-0 --timeout=180s >/dev/null
  vault_cluster scale statefulset/openbao --replicas=1 >/dev/null
  wait_status '.initialized == false' "the new vault does not answer"
fi
status | jq -e .recovery_seal >/dev/null || die "the vault has no KMS seal: it would need unseal keys at every restart"
# Proves the secret can be written before there is anything to lose.
printf '{"state":"initialising"}' | store || die "cannot write $RECOVERY_SECRET: the vault was not initialised"

init="$(vault_cluster exec openbao-0 -c openbao -- env BAO_SKIP_VERIFY=true \
  bao operator init -recovery-shares=5 -recovery-threshold=3 -format=json)" ||
  die "operator init did not answer. If the vault is initialised now, its keys are lost. $start_over"
root_token="$(printf '%s' "$init" | jq -er .root_token)"
finish() {
  local status=$?
  [[ -z "$root_token" ]] || drop_root_token || log "the root token could not be revoked"
  if (( status != 0 )); then log "stopped after the vault was initialised. $start_over"; fi
}
trap finish EXIT
for attempt in 1 2 3 4 5; do
  printf '%s' "$init" | jq -c '{recovery_keys_b64, recovery_keys_threshold}' | store && break
  (( attempt < 5 )) || die "the recovery keys could not be stored in $RECOVERY_SECRET and are lost"
  sleep "$POLL_SECONDS"
done
unset init
log "initialised; the recovery keys are in $RECOVERY_SECRET"

wait_status '.sealed == false' "the KMS seal did not unseal the vault"

# The openbao-init job reads the token from this Secret.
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
# The SHA-256 of the certificate's public key, in hexadecimal, which loop-runtime-api checks.
vault_cluster get secret openbao-tls -o 'jsonpath={.data.tls\.crt}' | base64 -d |
  openssl x509 -pubkey -noout | openssl pkey -pubin -outform DER | openssl dgst -sha256 -r | cut -d' ' -f1 |
  apply_secret core loop-runtime-system openbao-spki-pin OPENBAO_SPKI_PIN_SHA256
# The AppRole last: both halves on core say the vault is set up.
as_root read -field=role_id auth/approle/role/loop-runtime-api/role-id |
  apply_secret core loop-runtime-system loop-runtime-openbao-approle OPENBAO_VAULT_ROLE_ID
as_root write -f -field=secret_id auth/approle/role/loop-runtime-api/secret-id |
  apply_secret core loop-runtime-system loop-runtime-openbao-approle OPENBAO_VAULT_SECRET_ID

trap - EXIT
drop_root_token || die "the vault is set up, and the root token could not be revoked: do it by hand before anything else"
log "set up; the root token is revoked"
