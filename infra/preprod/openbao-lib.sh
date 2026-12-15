# shellcheck shell=bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# What openbao-init.sh and openbao-ready.sh both ask of the vault. Sourced; the caller defines log.

TIMEOUT_SECONDS="${OPENBAO_TIMEOUT_SECONDS:-300}"
POLL_SECONDS="${OPENBAO_POLL_SECONDS:-3}"

die() { log "$*"; exit 1; }
vault_cluster() { kubectl --context secrets -n secrets-system "$@"; }
core() { kubectl --context core "$@"; }

status() {
  vault_cluster exec openbao-0 -c openbao -- env BAO_SKIP_VERIFY=true bao status -format=json 2>/dev/null || true
}
# wait_status <jq filter> <what>: polls until the filter holds for `bao status`.
wait_status() {
  local deadline=$(( $(date +%s) + TIMEOUT_SECONDS ))
  until status | jq -e "$1" >/dev/null 2>&1; do
    (( $(date +%s) < deadline )) || die "$2 after ${TIMEOUT_SECONDS}s"
    sleep "$POLL_SECONDS"
  done
}
# "role secret" once core holds both halves of loop-runtime-api's AppRole. A core that does not
# answer is an error, not an absent Secret: --recreate-vault decides on this.
approle_halves() {
  core -n loop-runtime-system get secret loop-runtime-openbao-approle --ignore-not-found \
    -o 'go-template={{if .data.OPENBAO_VAULT_ROLE_ID}}role {{end}}{{if .data.OPENBAO_VAULT_SECRET_ID}}secret{{end}}'
}
