#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# backup-credentials.sh, run as root on the single host production's machine (prod-host,
# getloopscale/loop-runtime#1910). Its PostgreSQL archives to S3 as the role
# loop-runtime-prod-host-postgres-backup-writer, reached through IAM Roles Anywhere, so no AWS
# access key exists anywhere (infra-live prod/us-east-1/prod-host/identity/postgres-backup-writer).
#
#   backup-credentials.sh enroll [--rotate]
#       Creates, under /etc/loopscale-prod/backup-pki, a CA made for the writer and a client key
#       pair with its certificate (CN loop-runtime-prod-host-postgres-backup, one year), then
#       destroys the CA's private key, so nothing can issue another certificate under that
#       anchor. The client key is written 0600 and never printed. Prints the CA certificate,
#       which is public: it goes to the infra-live unit as ca_certificate.
#   backup-credentials.sh install-helper
#       Installs aws_signing_helper SIGNING_HELPER_VERSION, checked against its sha256.
#   backup-credentials.sh install-timer
#       install-helper, then copies this script to /usr/local/sbin/loopscale-prod-backup-credentials
#       and backup-credentials.env, versioned beside it, to /etc/loopscale-prod, and enables
#       loopscale-prod-backup-credentials.timer.
#   backup-credentials.sh refresh
#       Buys a session of at most one hour with the client certificate and writes it to the
#       Secret the barman-cloud ObjectStore reads (ACCESS_KEY_ID, ACCESS_SECRET_KEY and
#       ACCESS_SESSION_TOKEN). The credentials go from the helper to kubectl through a pipe and
#       are never written to disk, printed or logged. The timer runs it every 20 minutes, so a
#       session is replaced long before it ends.
#
# The ARNs and the Secret's place come from /etc/loopscale-prod/backup-credentials.env, a copy of
# the versioned infra/prod-host/backup-credentials.env (not secret): TRUST_ANCHOR_ARN,
# PROFILE_ARN, ROLE_ARN, SECRET_NAMESPACE and SECRET_NAME.
# HOST_ROOT prefixes every path, for the tests.
set -euo pipefail

ROOT="${HOST_ROOT:-}"
CN=loop-runtime-prod-host-postgres-backup
DAYS=365
PKI="$ROOT/etc/loopscale-prod/backup-pki"
CONFIG="$ROOT/etc/loopscale-prod/backup-credentials.env"
HELPER="$ROOT/usr/local/bin/aws_signing_helper"
SIGNING_HELPER_VERSION=1.8.7
SIGNING_HELPER_SHA256=f11193c03ec71aec6f0f7523b734ba8d439f7c85dc09fa77011ea5e67ae33061
SIGNING_HELPER_URL="https://rolesanywhere.amazonaws.com/releases/$SIGNING_HELPER_VERSION/X86_64/Linux/Amzn2023/aws_signing_helper"
if [[ -n $ROOT ]]; then
  SIGNING_HELPER_SHA256="${TEST_SIGNING_HELPER_SHA256:-$SIGNING_HELPER_SHA256}"
fi
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
UNITS="$ROOT/etc/systemd/system"
SBIN="$ROOT/usr/local/sbin/loopscale-prod-backup-credentials"
KUBECTL=(k3s kubectl --kubeconfig "$ROOT/etc/rancher/k3s/k3s.yaml")

fail() { echo "backup-credentials.sh: $*" >&2; exit 1; }
[[ $EUID -eq 0 || -n $ROOT ]] || fail "run as root"

enroll() {
  if [[ -e $PKI/client.key && ${1:-} != --rotate ]]; then
    fail "$PKI already holds a key pair; pass --rotate to replace it"
  fi
  umask 077
  install -d -m 700 "$PKI"
  local work
  work=$(mktemp -d)
  trap 'rm -rf "$work"' RETURN
  openssl ecparam -name prime256v1 -genkey -noout -out "$work/ca.key"
  openssl req -x509 -new -key "$work/ca.key" -sha256 -days "$DAYS" -subj "/O=LoopScale/CN=$CN-ca" \
    -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" -out "$work/ca.crt"
  openssl ecparam -name prime256v1 -genkey -noout -out "$work/client.key"
  openssl req -new -key "$work/client.key" -subj "/O=LoopScale/CN=$CN" -out "$work/client.csr"
  printf '%s\n' "basicConstraints=critical,CA:FALSE" "keyUsage=critical,digitalSignature" \
    "extendedKeyUsage=clientAuth" >"$work/leaf.ext"
  openssl x509 -req -in "$work/client.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" -CAcreateserial \
    -sha256 -days "$DAYS" -extfile "$work/leaf.ext" -out "$work/client.crt" 2>/dev/null
  openssl verify -CAfile "$work/ca.crt" "$work/client.crt" >/dev/null
  install -m 600 "$work/client.key" "$PKI/client.key"
  install -m 644 "$work/client.crt" "$PKI/client.crt"
  install -m 644 "$work/ca.crt" "$PKI/ca.crt"
  # The CA's key goes with $work.
  cat "$PKI/ca.crt"
}

install_helper() {
  if [[ -x $HELPER ]] && [[ "$(sha256sum "$HELPER" | cut -d' ' -f1)" == "$SIGNING_HELPER_SHA256" ]]; then
    return
  fi
  install -d -m 755 "$(dirname "$HELPER")"
  curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$HELPER.new" "$SIGNING_HELPER_URL"
  local got
  got="$(sha256sum "$HELPER.new" | cut -d' ' -f1)"
  if [[ $got != "$SIGNING_HELPER_SHA256" ]]; then
    rm -f "$HELPER.new"
    fail "aws_signing_helper $SIGNING_HELPER_VERSION has sha256 $got, want $SIGNING_HELPER_SHA256"
  fi
  chmod 755 "$HELPER.new"
  mv -f "$HELPER.new" "$HELPER"
}

install_timer() {
  install_helper
  install -d -m 755 "$(dirname "$SBIN")" "$UNITS"
  install -m 755 "$HERE/backup-credentials.sh" "$SBIN"
  install -d -m 755 "$(dirname "$CONFIG")"
  install -m 644 "$HERE/backup-credentials.env" "$CONFIG"
  install -m 644 "$HERE/systemd/loopscale-prod-backup-credentials.service" "$HERE/systemd/loopscale-prod-backup-credentials.timer" "$UNITS/"
  systemctl daemon-reload
  systemctl enable --now --quiet loopscale-prod-backup-credentials.timer
  echo "backup-credentials.sh: loopscale-prod-backup-credentials.timer refreshes the session every 20 minutes"
}

# secret_manifest <namespace> <name>: reads the helper's credential-process JSON on stdin and
# prints the Secret, with the values base64 encoded, on stdout. Fails, printing no value, when a
# field is missing.
secret_manifest() {
  python3 -I -c '
import base64, json, sys
ns, name = sys.argv[1], sys.argv[2]
try:
    c = json.load(sys.stdin)
    data = {k: base64.b64encode(c[f].encode()).decode() for k, f in
            (("ACCESS_KEY_ID", "AccessKeyId"), ("ACCESS_SECRET_KEY", "SecretAccessKey"), ("ACCESS_SESSION_TOKEN", "SessionToken"))}
except (ValueError, KeyError, TypeError, AttributeError):
    sys.exit("backup-credentials.sh: the signing helper returned no complete session")
json.dump({"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
           "metadata": {"name": name, "namespace": ns, "labels": {"app.kubernetes.io/managed-by": "backup-credentials"}},
           "data": data}, sys.stdout)
' "$1" "$2"
}

refresh() {
  [[ -r $CONFIG ]] || fail "$CONFIG is missing"
  local TRUST_ANCHOR_ARN="" PROFILE_ARN="" ROLE_ARN="" SECRET_NAMESPACE="" SECRET_NAME=""
  # shellcheck disable=SC1090
  . "$CONFIG"
  local v
  for v in TRUST_ANCHOR_ARN PROFILE_ARN ROLE_ARN SECRET_NAMESPACE SECRET_NAME; do
    [[ -n ${!v} ]] || fail "$CONFIG sets no $v"
  done
  [[ -r $PKI/client.key && -r $PKI/client.crt ]] || fail "$PKI holds no client key pair: run enroll"
  [[ -x $HELPER ]] || fail "$HELPER is missing: run install-helper"
  # pipefail: a helper that fails leaves the Secret as it was.
  "$HELPER" credential-process --certificate "$PKI/client.crt" --private-key "$PKI/client.key" \
    --trust-anchor-arn "$TRUST_ANCHOR_ARN" --profile-arn "$PROFILE_ARN" --role-arn "$ROLE_ARN" \
    --session-duration 3600 |
    secret_manifest "$SECRET_NAMESPACE" "$SECRET_NAME" |
    "${KUBECTL[@]}" apply -f - >/dev/null
  echo "backup-credentials.sh: $SECRET_NAMESPACE/$SECRET_NAME holds a new one hour session"
}

case "${1:-}" in
  enroll) enroll "${2:-}" ;;
  install-helper) install_helper ;;
  install-timer) install_timer ;;
  refresh) refresh ;;
  *) fail "usage: backup-credentials.sh enroll [--rotate]|install-helper|install-timer|refresh" ;;
esac
