#!/usr/bin/env bash
# The certificate of the host customers reach their databases at (EDGE_DB_HOST), issued by
# Let's Encrypt over DNS-01 with lego's Hostinger provider, like the apps' wildcard
# (apps-certificate.sh), and written as the TLS Secret the tenant cluster's PgBouncer
# presents (pooler.clientTLSSecret of infra/helm/platform-postgres). TLS runs from the client
# to PgBouncer, so this is the certificate a client checks with sslmode=verify-full.
#
# The Secret is written on every run, not only when lego renews: a rebuild recreates the
# namespace without it, and lego keeps the certificate across rebuilds.
#
#   EDGE_DB_HOST          the database host, e.g. db.staging.getloopscale.app
#   EDGE_LEGO_DIR         lego's directory (account and certificates), kept across rebuilds
#   EDGE_DNS_TOKEN_FILE   file holding the Hostinger API token; it is never printed
#   EDGE_CERT_EMAIL       the ACME account's contact
#   DB_CERT_CONTEXT       the kubectl context of the cluster the tenant clusters run on
#   DB_CERT_NAMESPACE     the tenant clusters' namespace
#   DB_CERT_SECRET        the Secret's name
set -euo pipefail
: "${EDGE_DB_HOST:?}" "${EDGE_LEGO_DIR:?}" "${EDGE_DNS_TOKEN_FILE:?}" "${EDGE_CERT_EMAIL:?}"
: "${DB_CERT_CONTEXT:?}" "${DB_CERT_NAMESPACE:?}" "${DB_CERT_SECRET:?}"
if [ ! -r "$EDGE_DNS_TOKEN_FILE" ]; then
  echo "cannot read the Hostinger API token at $EDGE_DNS_TOKEN_FILE" >&2
  exit 1
fi
HOSTINGER_API_TOKEN=$(<"$EDGE_DNS_TOKEN_FILE")
export HOSTINGER_API_TOKEN
export HOSTINGER_PROPAGATION_TIMEOUT="${HOSTINGER_PROPAGATION_TIMEOUT:-600}"
export HOSTINGER_POLLING_INTERVAL="${HOSTINGER_POLLING_INTERVAL:-10}"
install -d -m 0700 "$EDGE_LEGO_DIR"
lego run --dns hostinger --domains "$EDGE_DB_HOST" --email "$EDGE_CERT_EMAIL" --accept-tos \
  --path "$EDGE_LEGO_DIR"

crt="$EDGE_LEGO_DIR/certificates/$EDGE_DB_HOST.crt"
key="$EDGE_LEGO_DIR/certificates/$EDGE_DB_HOST.key"
for f in "$crt" "$key"; do
  [ -s "$f" ] || { echo "lego left no $f" >&2; exit 1; }
done
kubectl --context "$DB_CERT_CONTEXT" -n "$DB_CERT_NAMESPACE" create secret tls "$DB_CERT_SECRET" \
  --cert="$crt" --key="$key" --dry-run=client -o yaml |
  kubectl --context "$DB_CERT_CONTEXT" apply -f - >/dev/null
echo "db certificate: $EDGE_DB_HOST in $DB_CERT_NAMESPACE/$DB_CERT_SECRET"
