#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# registry-credentials.sh, run as root on the single host production's machine (prod-host,
# getloopscale/loop-runtime#1910). The console's images are private, so loop-console's publish
# copies them by digest into ECR in loopscale-prod, and the host pulls them as the role
# loop-runtime-prod-host-registry-reader, reached through IAM Roles Anywhere with the client
# certificate backup-credentials.sh enrolled. No access key and no long-lived token exist.
#
#   registry-credentials.sh refresh
#       Buys a session of at most one hour with the client certificate, trades it for an ECR
#       login (registry-login.py, twelve hours) and writes it to the image pull Secret the
#       pods name, in each namespace that pulls from ECR: the console's and the data-plane
#       services'. The credentials go from the helper to kubectl through pipes and are
#       never written to disk, printed or logged. A failure at any step leaves the Secret as it
#       was. The timer runs it every 6 hours.
#   registry-credentials.sh install-timer
#       Copies this script and registry-login.py under /usr/local/sbin, and
#       registry-credentials.env, versioned beside it, to /etc/loopscale-prod, and enables
#       loopscale-prod-registry-credentials.timer. The signing helper comes from
#       backup-credentials.sh install-helper.
#
# The ARNs and the Secret's place come from /etc/loopscale-prod/registry-credentials.env, a copy
# of the versioned infra/prod-host/registry-credentials.env (not secret): TRUST_ANCHOR_ARN,
# PROFILE_ARN, ROLE_ARN, REGISTRY, SECRET_NAMESPACES (separated by spaces) and SECRET_NAME.
# HOST_ROOT prefixes every path, for the tests.
set -euo pipefail

ROOT="${HOST_ROOT:-}"
REGION=us-east-1
PKI="$ROOT/etc/loopscale-prod/backup-pki"
CONFIG="$ROOT/etc/loopscale-prod/registry-credentials.env"
HELPER="$ROOT/usr/local/bin/aws_signing_helper"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
UNITS="$ROOT/etc/systemd/system"
SBIN="$ROOT/usr/local/sbin"
KUBECTL=(k3s kubectl --kubeconfig "$ROOT/etc/rancher/k3s/k3s.yaml")
if [[ -z $ROOT ]]; then
  unset ECR_ENDPOINT
fi

fail() { echo "registry-credentials.sh: $*" >&2; exit 1; }
[[ $EUID -eq 0 || -n $ROOT ]] || fail "run as root"

install_timer() {
  install -d -m 755 "$SBIN" "$UNITS"
  install -m 755 "$HERE/registry-credentials.sh" "$SBIN/loopscale-prod-registry-credentials"
  install -m 755 "$HERE/registry-login.py" "$SBIN/registry-login.py"
  install -d -m 755 "$(dirname "$CONFIG")"
  install -m 644 "$HERE/registry-credentials.env" "$CONFIG"
  install -m 644 "$HERE/systemd/loopscale-prod-registry-credentials.service" "$HERE/systemd/loopscale-prod-registry-credentials.timer" "$UNITS/"
  systemctl daemon-reload
  systemctl enable --now --quiet loopscale-prod-registry-credentials.timer
  echo "registry-credentials.sh: loopscale-prod-registry-credentials.timer refreshes the registry login every 6 hours"
}

refresh() {
  [[ -r $CONFIG ]] || fail "$CONFIG is missing"
  local TRUST_ANCHOR_ARN="" PROFILE_ARN="" ROLE_ARN="" REGISTRY="" SECRET_NAMESPACES="" SECRET_NAME=""
  # shellcheck disable=SC1090
  . "$CONFIG"
  local v
  for v in TRUST_ANCHOR_ARN PROFILE_ARN ROLE_ARN REGISTRY SECRET_NAMESPACES SECRET_NAME; do
    [[ -n ${!v} ]] || fail "$CONFIG sets no $v"
  done
  [[ -r $PKI/client.key && -r $PKI/client.crt ]] || fail "$PKI holds no readable client key pair: run backup-credentials.sh enroll"
  [[ -x $HELPER ]] || fail "$HELPER is missing: run backup-credentials.sh install-helper"
  # pipefail: a helper or a login that fails leaves the Secret as it was, and kubectl reads
  # nothing until registry-login.py has printed a whole Secret.
  local manifest
  manifest=$("$HELPER" credential-process --certificate "$PKI/client.crt" --private-key "$PKI/client.key" \
    --trust-anchor-arn "$TRUST_ANCHOR_ARN" --profile-arn "$PROFILE_ARN" --role-arn "$ROLE_ARN" \
    --session-duration 3600 |
    python3 -I "$HERE/registry-login.py" "$REGION" "$REGISTRY" "$SECRET_NAMESPACES" "$SECRET_NAME") ||
    fail "no new registry login; $SECRET_NAME is left as it was in $SECRET_NAMESPACES"
  printf '%s' "$manifest" | "${KUBECTL[@]}" apply -f - >/dev/null
  echo "registry-credentials.sh: $SECRET_NAME holds a new registry login for $REGISTRY in $SECRET_NAMESPACES"
}

case "${1:-}" in
  install-timer) install_timer ;;
  refresh) refresh ;;
  *) fail "usage: registry-credentials.sh install-timer|refresh" ;;
esac
