#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# openbao-audit-check.sh
#
# Proves OpenBao's audit trail (#553) on every staging deploy. It writes a secret with a
# random value and reads it back, then checks that:
#   1. the read is in Loki and in the file on the audit volume, with the value as an HMAC;
#   2. the value itself is in neither;
#   3. the metrics store has OpenBao's own count of audited requests and Promtail's, the
#      two series the audit alerts compare.
# The value protects nothing, so it may be printed; the root token never is.
set -euo pipefail

SECRETS_CONTEXT="${SECRETS_CONTEXT:-secrets}"
BUILD_CONTEXT="${BUILD_CONTEXT:-build}"
INIT_FILE="${OPENBAO_INIT_FILE:-/var/lib/loop-runtime-staging/openbao-init.json}"
METRICS_STORE_URL="${METRICS_STORE_URL:-http://10.77.0.1:9090}"
TIMEOUT_SECONDS="${OPENBAO_AUDIT_CHECK_TIMEOUT_SECONDS:-240}"
POLL_SECONDS="${OPENBAO_AUDIT_CHECK_POLL_SECONDS:-5}"
SECRET_PATH=audit-check/marker
AUDIT_FILE=/openbao/audit/audit.log

log() { printf 'openbao-audit-check: %s\n' "$*" >&2; }
fail() { log "error: $*"; exit 1; }

root_token=$(jq -er .root_token "$INIT_FILE") || fail "$INIT_FILE holds no root_token"
bao() {
  kubectl --context "$SECRETS_CONTEXT" -n secrets-system exec openbao-0 -c openbao -- \
    env BAO_TOKEN="$root_token" BAO_SKIP_VERIFY=true bao "$@"
}
# in_file <text>: how many lines of the audit file and of its newest rotated one hold it.
in_file() {
  # shellcheck disable=SC2016 # expanded by the pod's shell
  kubectl --context "$SECRETS_CONTEXT" -n secrets-system exec openbao-0 -c openbao -- \
    sh -c 'cat "$1.1" "$1" 2>/dev/null | grep -cF -- "$2" || true' sh "$AUDIT_FILE" "$1"
}
# loki <LogQL>: the lines since the check started.
loki() {
  local url
  url="http://localhost:3100/loki/api/v1/query_range?limit=100&start=${started}000000000&query=$(jq -rn --arg q "$1" '$q|@uri')"
  kubectl --context "$BUILD_CONTEXT" -n monitoring exec statefulset/loki -c loki -- \
    wget -qO- --header 'X-Scope-OrgID: platform' "$url" | jq -r '.data.result[].values[][1]'
}
# metric <PromQL>: whether the store answers it with at least one series.
metric() {
  curl -fsS --max-time 15 -G --data-urlencode "query=$1" "$METRICS_STORE_URL/api/v1/query" | jq -e '.data.result | length > 0' >/dev/null
}
deadline=$(( $(date +%s) + TIMEOUT_SECONDS ))
# wait_for <what> <command>...: polls until the command succeeds or the deadline passes.
wait_for() {
  local what=$1
  shift
  until "$@"; do
    (( $(date +%s) < deadline )) || fail "$what did not appear within ${TIMEOUT_SECONDS}s"
    sleep "$POLL_SECONDS"
  done
}

started=$(date +%s)
value="marker-$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
bao kv put -mount=secret "$SECRET_PATH" "value=$value" >/dev/null
[[ "$(bao kv get -mount=secret -field=value "$SECRET_PATH")" == "$value" ]] || fail "OpenBao did not return the marker it was given"

read_entry="{cluster=\"secrets\", loop_runtime_component=\"vault-audit\"} |= \"secret/data/$SECRET_PATH\" |= \`\"type\":\"response\"\` |= \`\"operation\":\"read\"\` |= \"hmac-sha256:\""
# shellcheck disable=SC2329 # called through wait_for
read_in_loki() { [[ -n "$(loki "$read_entry")" ]]; }
wait_for "the read of secret/$SECRET_PATH in Loki" read_in_loki
(( $(in_file "secret/data/$SECRET_PATH") > 0 )) || fail "the read of secret/$SECRET_PATH is not in $AUDIT_FILE"

# The read is in Loki, so the write before it is too: a value logged in clear would be here.
leaked=$(loki "{cluster=\"secrets\"} |= \"$value\"") || fail "could not ask Loki for the secret's value"
[[ -z "$leaked" ]] || fail "the secret's value is in Loki in clear"
(( $(in_file "$value") == 0 )) || fail "the secret's value is in $AUDIT_FILE in clear"

wait_for "OpenBao's count of audited requests in the metrics store" metric 'vault_audit_log_request_count{cluster="secrets",job="openbao-telemetry"}'
wait_for "the file device's count in the metrics store" metric 'vault_audit_file__log_request_count{cluster="secrets",job="openbao-telemetry"}'
wait_for "Promtail's audit counter in the metrics store" metric 'vault_audit_log_request_count{cluster="secrets",type="success"}'
wait_for "the last audit entry's time in the metrics store" metric 'vault_audit_log_entry_timestamp_seconds{cluster="secrets"}'
log "the read of secret/$SECRET_PATH is in Loki and on the audit volume, its value in neither, and the store has the audit counters"
