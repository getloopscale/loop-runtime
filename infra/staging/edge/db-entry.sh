#!/usr/bin/env bash
# The host's public port 5432, forwarded to the `postgres` entry point of the core cluster's
# Traefik, a fixed node port on every node (infra/helm/traefik/values-postgres-entry.yaml).
# Traefik routes on the SNI and passes TLS through to the tenant pooler, so this forward
# only moves bytes. It listens on the public address alone: the AWS emulator holds 5432 on
# the emulator network.
#
# The listening address and the node change with a rebuild, so they are written as drop-ins
# of loop-runtime-db-entry.socket and .service (infra/staging/systemd).
#
#   DB_ENTRY_ADDRESS     the host's public IPv4 address
#   DB_ENTRY_CONTEXT     the kubectl context of the core cluster
#   DB_ENTRY_NODE_PORT   Traefik's node port for the postgres entry point
#   DB_ENTRY_UNIT_DIR    where the drop-ins go (default /etc/systemd/system)
set -euo pipefail
: "${DB_ENTRY_ADDRESS:?}" "${DB_ENTRY_CONTEXT:?}" "${DB_ENTRY_NODE_PORT:?}"
units="${DB_ENTRY_UNIT_DIR:-/etc/systemd/system}"
# A worker node: the control plane runs no Traefik and may not serve node ports.
node=$(kubectl --context "$DB_ENTRY_CONTEXT" get nodes -l '!node-role.kubernetes.io/control-plane' \
  -o jsonpath='{range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}' | head -1)
if [ -z "$node" ]; then
  echo "no worker node in $DB_ENTRY_CONTEXT to forward 5432 to" >&2
  exit 1
fi
# Per-source limits first, so the port never listens without them (db-entry.nft).
nft -f "$(dirname "$0")/db-entry.nft"
install -d -m 0755 "$units/loop-runtime-db-entry.socket.d" "$units/loop-runtime-db-entry.service.d"
printf '[Socket]\nListenStream=\nListenStream=%s:5432\n' "$DB_ENTRY_ADDRESS" \
  >"$units/loop-runtime-db-entry.socket.d/address.conf"
printf '[Service]\nExecStart=\nExecStart=/usr/lib/systemd/systemd-socket-proxyd %s:%s\n' "$node" "$DB_ENTRY_NODE_PORT" \
  >"$units/loop-runtime-db-entry.service.d/target.conf"
systemctl daemon-reload
systemctl enable loop-runtime-db-entry.socket >/dev/null
# A running proxy keeps its old target; the next connection starts one with the new one.
systemctl stop loop-runtime-db-entry.service 2>/dev/null || true
systemctl restart loop-runtime-db-entry.socket
echo "db entry: $DB_ENTRY_ADDRESS:5432 -> $node:$DB_ENTRY_NODE_PORT"
