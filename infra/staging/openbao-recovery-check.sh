#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# openbao-recovery-check.sh
#
# Proves on every staging deploy that the recovery keys still produce a root token (#573):
# it makes one from three of the keys in the init file, uses it once and revokes it. Neither
# the keys nor the token are printed.
set -euo pipefail

INIT_FILE="${OPENBAO_INIT_FILE:-/var/lib/loop-runtime-staging/openbao-init.json}"
export OPENBAO_EXEC="${OPENBAO_EXEC:-kubectl --context ${SECRETS_CONTEXT:-secrets} -n secrets-system exec -i openbao-0 -c openbao --}"
read -ra EXEC <<<"$OPENBAO_EXEC"

log() { printf 'openbao-recovery-check: %s\n' "$*" >&2; }
fail() { log "error: $*"; exit 1; }
# bao <args>: runs bao in the pod with the token on standard input.
bao() {
  # shellcheck disable=SC2016 # expanded by the pod's shell
  "${EXEC[@]}" sh -c 'read -r BAO_TOKEN; export BAO_TOKEN BAO_SKIP_VERIFY=true; exec bao "$@"' sh "$@"
}

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
jq -er '.recovery_keys_b64[:3][]' "$INIT_FILE" \
  | bash "$(dirname "${BASH_SOURCE[0]}")/../scripts/openbao/root-token-from-recovery-keys.sh" "$dir/token" \
  || fail "the recovery keys of $INIT_FILE gave no root token"
policies=$(bao token lookup -format=json <"$dir/token" | jq -c .data.policies) || fail "OpenBao does not accept the token it generated"
bao token revoke -self <"$dir/token" >/dev/null || fail "could not revoke the token of this check"
[[ "$policies" == '["root"]' ]] || fail "the token has policies $policies, not root"
log "three recovery keys gave a root token, now revoked"
