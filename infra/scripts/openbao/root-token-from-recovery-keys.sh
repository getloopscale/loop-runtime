#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# root-token-from-recovery-keys.sh <token-file>
#
# Produces a new root token from a quorum of recovery keys (unseal keys, on a vault sealed
# with Shamir shares), for when the last root token was revoked or lost (#573). The keys are
# read from standard input, one per line; the token goes to <token-file>, mode 0600, and
# neither is ever printed or passed as an argument. Revoke the token when the work is done:
#   bao token revoke -self
#
# OpenBao must be unsealed. It allows this on a listener of the pod's loopback only
# (infra/helmfile/secrets.helmfile.yaml.gotmpl), so it takes `kubectl exec` on the pod.
#
# Env: OPENBAO_CONTEXT (kubectl context, default: secrets), OPENBAO_NAMESPACE, OPENBAO_POD
# (the active server), or OPENBAO_EXEC, the whole command that runs another in the pod.
set -euo pipefail
umask 077

TOKEN_FILE="${1:?usage: root-token-from-recovery-keys.sh <token-file> < keys}"
read -ra EXEC <<<"${OPENBAO_EXEC:-kubectl --context ${OPENBAO_CONTEXT:-secrets} -n ${OPENBAO_NAMESPACE:-secrets-system} exec -i ${OPENBAO_POD:-openbao-0} -c openbao --}"

log() { printf 'openbao-root-token: %s\n' "$*" >&2; }
fail() { log "error: $*"; exit 1; }
generate_root() { "${EXEC[@]}" bao operator generate-root -address=http://127.0.0.1:8202 "$@"; }
# field <name>: the field of the JSON on standard input.
field() { python3 -c 'import json,sys; print(json.load(sys.stdin).get(sys.argv[1], ""))' "$1"; }

[[ ! -e "$TOKEN_FILE" ]] || fail "$TOKEN_FILE exists"
started=$(generate_root -status -format=json </dev/null | field started) || fail "OpenBao does not allow generate-root on its loopback listener"
if [[ "$started" == True ]]; then
  log "cancelling an attempt that was left open"
  generate_root -cancel </dev/null >/dev/null
fi

attempt=$(generate_root -init -format=json </dev/null)
nonce=$(field nonce <<<"$attempt")
trap 'generate_root -cancel </dev/null >/dev/null 2>&1 || true' EXIT
answer=""
given=0
while read -r key && [[ -n "$key" ]]; do
  answer=$(generate_root -nonce="$nonce" -format=json - <<<"$key") || fail "OpenBao refused key $((given + 1))"
  given=$((given + 1))
  [[ "$(field complete <<<"$answer")" != True ]] || break
done
[[ -n "$answer" && "$(field complete <<<"$answer")" == True ]] \
  || fail "$given keys are not a quorum: OpenBao asks for $(field required <<<"$attempt")"
trap - EXIT

# The token comes encoded with the one-time password of the attempt. Decoded here, so that
# neither is an argument of a process.
printf '%s\n%s\n' "$attempt" "$answer" | python3 -c '
import base64, json, sys
decoder, text = json.JSONDecoder(), sys.stdin.read()
attempt, end = decoder.raw_decode(text)
answer, _ = decoder.raw_decode(text[end:].lstrip())
encoded = answer.get("encoded_token") or answer["encoded_root_token"]
raw = base64.b64decode(encoded + "=" * (-len(encoded) % 4))
print(bytes(a ^ b for a, b in zip(raw, attempt["otp"].encode(), strict=True)).decode())
' >"$TOKEN_FILE"
log "a root token is in $TOKEN_FILE; revoke it when the work is done"
