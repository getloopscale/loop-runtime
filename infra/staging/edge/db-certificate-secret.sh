#!/usr/bin/env bash
# Writes the certificate of the customer database host, as lego keeps it on this host, into
# the TLS Secret the database proxy and the tenant cluster's PgBouncer present. Issuing and
# renewing are db-certificate.sh's job; this only writes what is already on disk, so it runs
# wherever the Secret may be missing:
#   - db-certificate.sh, after every renewal check;
#   - task staging:platform, before the core sync. A rebuild recreates the core cluster
#     without the Secret, and the proxy that mounts it never becomes ready without it.
#
#   EDGE_DB_HOST          the database host, e.g. db.staging.getloopscale.app
#   EDGE_LEGO_DIR         lego's directory (account and certificates), kept across rebuilds
#   DB_CERT_CONTEXT       the kubectl context of the cluster the tenant clusters run on
#   DB_CERT_NAMESPACE     the tenant clusters' namespace
#   DB_CERT_SECRET        the Secret's name
#   DB_CERT_POOLER        the Pooler that presents it
set -euo pipefail
: "${EDGE_DB_HOST:?}" "${EDGE_LEGO_DIR:?}"
: "${DB_CERT_CONTEXT:?}" "${DB_CERT_NAMESPACE:?}" "${DB_CERT_SECRET:?}" "${DB_CERT_POOLER:?}"
# `db-certificate-secret.sh versions`: the Secret's resource version and the version the pooler
# was told, failing while either is missing. The staging deploy hands it to on-change.sh as a
# probe, so the Secret is written again when it or the pooler changed outside the deploy.
if [ "${1:-}" = versions ]; then
  kubectl --context "$DB_CERT_CONTEXT" -n "$DB_CERT_NAMESPACE" get secret "$DB_CERT_SECRET" -o 'jsonpath={.metadata.resourceVersion}{"\n"}'
  kubectl --context "$DB_CERT_CONTEXT" -n "$DB_CERT_NAMESPACE" get pooler "$DB_CERT_POOLER" \
    -o 'jsonpath={.metadata.annotations.loopscale\.dev/client-tls-version}{"\n"}'
  exit 0
fi
crt="$EDGE_LEGO_DIR/certificates/$EDGE_DB_HOST.crt"
key="$EDGE_LEGO_DIR/certificates/$EDGE_DB_HOST.key"
for f in "$crt" "$key"; do
  if [ ! -s "$f" ]; then
    echo "no certificate for $EDGE_DB_HOST at $f; issue it with: systemctl start loop-runtime-db-certificate.service" >&2
    exit 1
  fi
done
kubectl --context "$DB_CERT_CONTEXT" create namespace "$DB_CERT_NAMESPACE" --dry-run=client -o yaml |
  kubectl --context "$DB_CERT_CONTEXT" apply -f - >/dev/null
kubectl --context "$DB_CERT_CONTEXT" -n "$DB_CERT_NAMESPACE" create secret tls "$DB_CERT_SECRET" \
  --cert="$crt" --key="$key" --dry-run=client -o yaml |
  kubectl --context "$DB_CERT_CONTEXT" apply -f - >/dev/null
# CloudNativePG does not notice a change to the Secret by itself, and PgBouncer would keep the
# old certificate until it expired. Stamping the Secret's version on the Pooler makes the
# operator reconcile, and PgBouncer reloads the certificate without a restart. An unchanged
# version is a no-op. Before the core sync there is no Pooler yet, and the one it creates reads
# the Secret written above.
if kubectl --context "$DB_CERT_CONTEXT" -n "$DB_CERT_NAMESPACE" get pooler "$DB_CERT_POOLER" >/dev/null 2>&1; then
  version=$(kubectl --context "$DB_CERT_CONTEXT" -n "$DB_CERT_NAMESPACE" get secret "$DB_CERT_SECRET" \
    -o jsonpath='{.metadata.resourceVersion}')
  kubectl --context "$DB_CERT_CONTEXT" -n "$DB_CERT_NAMESPACE" annotate pooler "$DB_CERT_POOLER" \
    "loopscale.dev/client-tls-version=$version" --overwrite >/dev/null
fi
echo "db certificate: $EDGE_DB_HOST in $DB_CERT_NAMESPACE/$DB_CERT_SECRET"
