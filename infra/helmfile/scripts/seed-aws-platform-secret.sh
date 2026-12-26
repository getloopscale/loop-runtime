#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# seed-aws-platform-secret.sh <secret-id>
#
# Fills in the keys the platform generates for itself in the Secrets Manager secret
# infra-live creates for that purpose (`security/secrets`, loop-runtime/<env>/platform). The
# aws-secrets-manager chart reads every one of them through External Secrets.
#
# Only MISSING keys are generated; a key that already has a value keeps it, so re-running
# is a no-op and a rotated value is never overwritten. A secret that does not hold a JSON
# object yet (infra-live creates it with a placeholder) starts from an empty one.
#
# The AWS CLI runs with whatever the caller's environment points it at: AWS itself, or
# the emulator in staging. No value is ever printed; the script reports key names only.
set -euo pipefail

SECRET_ID="${1:?usage: $0 <secret-id>}"

log() { printf '[seed-aws-platform-secret] %s\n' "$*" >&2; }

command -v aws >/dev/null || { log "ERROR: aws CLI not on PATH"; exit 2; }
command -v python3 >/dev/null || { log "ERROR: python3 not on PATH"; exit 2; }
command -v openssl >/dev/null || { log "ERROR: openssl not on PATH"; exit 2; }
ops_dir=""

current="$(aws secretsmanager get-secret-value --secret-id "$SECRET_ID" --query SecretString --output text)"

# key=generator. hex32 is 32 random bytes as hex (the API's AES key format, and a safe
# password alphabet for URIs); alnum32 is 32 characters for the Ory cookie/cipher keys,
# which require at least 32; placeholder marks a credential a third party issues;
# ed25519 is a signing key pair, made by openssl; noreply-email is hex32 at the reserved
# .invalid domain (RFC 2606), an address no mail can reach.
generated="$(CURRENT="$current" python3 -I - <<'PY'
import base64, json, os, secrets, string, subprocess, sys

wanted = {
    "database-api-password": "hex32",
    "database-worker-password": "hex32",
    "database-cloud-password": "hex32",
    # Kratos, Hydra and Gitea: the role each connects to its own database as, so a rotation
    # of the RDS master password never reaches their running pods (#807).
    "kratos-db-password": "hex32",
    "hydra-db-password": "hex32",
    "gitea-db-password": "hex32",
    "api-bootstrap-secret": "hex32",
    "api-argo-callback-secret": "hex32",
    "api-secret-encryption-key": "hex32",
    "service-auth-secret": "hex32",
    # The operator secret of loop-runtime-api's admin routes (X-Service-Auth on
    # /api/v1/admin/*), apart from the one loop-console holds. The validation run pins a
    # tenant on every cell with it.
    "api-admin-service-auth-secret": "hex32",
    "edge-route-token": "hex32",
    "session-token-secret": "hex32",
    "kratos-secret-default": "alnum32",
    "kratos-secret-cookie": "alnum32",
    "kratos-secret-cipher": "alnum32",
    "hydra-secret-system": "alnum32",
    "hydra-secret-cookie": "alnum32",
    # looptrace: its role on platform-postgres, and the token its first platform-admin
    # key is minted with.
    "looptrace-db-password": "hex32",
    "looptrace-worker-db-password": "hex32",
    "looptrace-admin-bootstrap-token": "hex32",
    # loopmem and looprag: the owner of each database on platform-postgres, the two
    # roles each serves requests and runs jobs as, and the token its first admin key is
    # minted with.
    "loopmem-db-password": "hex32",
    "loopmem-app-db-password": "hex32",
    "loopmem-worker-db-password": "hex32",
    "loopmem-admin-bootstrap-token": "hex32",
    "looprag-db-password": "hex32",
    "looprag-app-db-password": "hex32",
    "looprag-worker-db-password": "hex32",
    "looprag-admin-bootstrap-token": "hex32",
    # loopguardrails and loopprompt: the owner of each database on platform-postgres and
    # the token its first admin key is minted with.
    "loopguardrails-db-password": "hex32",
    "loopguardrails-admin-bootstrap-token": "hex32",
    "loopprompt-db-password": "hex32",
    "loopprompt-admin-bootstrap-token": "hex32",
    # loopstore: the owner of its database and the HMAC key its share links are signed
    # with. It reaches its bucket with the role of its service account, so no S3 key.
    "loopstore-db-password": "hex32",
    "loopstore-share-secret": "hex32",
    # loopskills: the owner of its database and the static platform key loop-console
    # mints tenant keys with (loopskills takes it from its environment, not a bootstrap).
    "loopskills-db-password": "hex32",
    "loopskills-platform-admin-key": "hex32",
    # loopdatabases: the owner of its directory database, the static platform key
    # loop-console mints workspace keys with, and the provisioner's role on the tenant
    # clusters (CREATEDB and CREATEROLE, never a superuser).
    "loopdatabases-db-password": "hex32",
    "loopdatabases-platform-admin-key": "hex32",
    "loopdatabases-provisioner-password": "hex32",
    # The database proxy's credential for loopdatabases' lookup route (loop-databases#5).
    "loopdatabases-proxy-key": "hex32",
    # LoopSandbox: its PostgreSQL password, the key that seals snapshots and paused
    # sandboxes, and the key that seals the secrets tenants store.
    "loopsandbox-db-password": "hex32",
    "loopsandbox-snapshot-key": "hex32",
    "loopsandbox-secrets-key": "hex32",
    # Grafana's admin login, email and password, where the environment serves Grafana at
    # a public host (environments/<env>.yaml grafana.publicHost). Grafana takes the email
    # as a login too, so it is random rather than its default admin@localhost. A host
    # that keeps its own values in platform-issued-keys.json writes them over these after
    # the seed.
    "grafana-admin-user": "hex32",
    "grafana-admin-email": "noreply-email",
    "grafana-admin-password": "hex32",
    # OpenAI issues the key loopmem and looprag embed with. Until the operator puts the
    # real one in the secret, the first embedding call fails with OpenAI's own refusal.
    "data-plane-openai-api-key": "placeholder",
    # Resend's API key is issued by Resend; the placeholder fails loudly on the first
    # send until the operator puts the real key in the secret.
    "resend-api-key": "placeholder",
    # The key loop-console signs its service calls with (LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY):
    # base64 of the 32-byte seed followed by the 32-byte public key, the form Go's
    # crypto/ed25519 reads. The public half is stored again under
    # service-auth-ed25519-public-key, for the services that verify the signature.
    "service-auth-ed25519-private-key": "ed25519",
    # The key the platform MCP server signs its service calls with, in the same form. It
    # has a key of its own so the API can tell its calls from loop-console's
    # (getloopscale/loop-runtime#399); its public half goes to
    # service-auth-mcp-ed25519-public-key.
    "service-auth-mcp-ed25519-private-key": "ed25519",
    # Argo CD's argocd-secret (#1002): the key its server signs sessions and tokens with,
    # and the admin password. The bcrypt hash Argo CD reads of that password is made
    # below, by loop-runtime-ops, because Python's standard library has no bcrypt.
    "argocd-server-secretkey": "hex32",
    "argocd-admin-password": "hex32",
}


def ed25519_private_key():
    # PKCS#8 and SubjectPublicKeyInfo both end with the 32 raw bytes of the key.
    pkcs8 = subprocess.run(["openssl", "genpkey", "-algorithm", "ed25519", "-outform", "DER"],
                           check=True, capture_output=True).stdout
    spki = subprocess.run(["openssl", "pkey", "-inform", "DER", "-pubout", "-outform", "DER"],
                          input=pkcs8, check=True, capture_output=True).stdout
    return base64.b64encode(pkcs8[-32:] + spki[-32:]).decode()

try:
    doc = json.loads(os.environ["CURRENT"])
except ValueError:
    doc = None
if not isinstance(doc, dict):
    doc = {}

# What a placeholder holds: the issuer's own prefix, so the value reads as a key that was
# never set and not as a malformed one.
placeholders = {"resend-api-key": "re_NOT_SET", "data-plane-openai-api-key": "sk-NOT_SET"}

alphabet = string.ascii_letters + string.digits
added = []
for key, kind in wanted.items():
    if doc.get(key):
        continue
    if kind == "placeholder":
        doc[key] = placeholders[key]
    elif kind == "hex32":
        doc[key] = secrets.token_hex(32)
    elif kind == "ed25519":
        doc[key] = ed25519_private_key()
    elif kind == "noreply-email":
        doc[key] = secrets.token_hex(32) + "@users.noreply.invalid"
    else:
        doc[key] = "".join(secrets.choice(alphabet) for _ in range(32))
    added.append(key)

# The public half follows the private key, also when an operator rotated the private one.
for prefix in ("service-auth-ed25519", "service-auth-mcp-ed25519"):
    public = base64.b64encode(base64.b64decode(doc[prefix + "-private-key"])[32:]).decode()
    if doc.get(prefix + "-public-key") != public:
        doc[prefix + "-public-key"] = public
        added.append(prefix + "-public-key")

print(json.dumps({"added": added, "doc": doc}))
PY
)"

# The admin password's bcrypt hash and the time it was set, kept as a pair with the
# password: made when the hash is missing or no longer matches (an operator rotated the
# password). The password goes to loop-runtime-ops on its standard input only.
ops="${LOOP_RUNTIME_OPS:-}"
if [[ -z "$ops" ]]; then
  command -v go >/dev/null || { log "ERROR: go not on PATH, and LOOP_RUNTIME_OPS names no loop-runtime-ops"; exit 2; }
  ops_dir="$(mktemp -d)"
  trap 'rm -rf "$ops_dir"' EXIT
  ops="$ops_dir/loop-runtime-ops"
  (cd "$(dirname "$0")/../../../cmd/loop-runtime-ops" && GOWORK=off go build -buildvcs=false -o "$ops" .)
fi
field() { python3 -I -c 'import json,sys; print(json.load(sys.stdin)["doc"].get(sys.argv[1], ""))' "$1" <<<"$generated"; }
admin_hash="$(field argocd-admin-password-bcrypt)"
if [[ -z "$admin_hash" ]] || ! field argocd-admin-password | tr -d '\n' | "$ops" argocd-admin-hash --check "$admin_hash"; then
  admin_hash="$(field argocd-admin-password | tr -d '\n' | "$ops" argocd-admin-hash)"
  generated="$(ADMIN_HASH="$admin_hash" MTIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)" python3 -I -c '
import json, os, sys
g = json.load(sys.stdin)
g["doc"]["argocd-admin-password-bcrypt"] = os.environ["ADMIN_HASH"]
g["doc"]["argocd-admin-password-mtime"] = os.environ["MTIME"]
g["added"] += ["argocd-admin-password-bcrypt", "argocd-admin-password-mtime"]
print(json.dumps(g))' <<<"$generated")"
fi

added="$(python3 -I -c 'import json,sys; print(" ".join(json.load(sys.stdin)["added"]))' <<<"$generated")"
if [[ -z "$added" ]]; then
  log "$SECRET_ID already holds every key; nothing to do"
  exit 0
fi

tmp="$(mktemp)"
trap 'rm -f "$tmp"; rm -rf "${ops_dir:-}"' EXIT
chmod 600 "$tmp"
python3 -I -c 'import json,sys; print(json.dumps(json.load(sys.stdin)["doc"]))' <<<"$generated" >"$tmp"
aws secretsmanager put-secret-value --secret-id "$SECRET_ID" --secret-string "file://$tmp" >/dev/null
log "$SECRET_ID: generated $added"
