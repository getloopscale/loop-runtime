#!/usr/bin/env bash
# The host's public port 5432, taken by HAProxy and sent to the database proxy
# (loop-databases#5) on every worker of the core cluster, each connection opened with a PROXY
# protocol v2 header that carries the client's address. The proxy refuses a client outside a
# database's allowed sources before PgBouncer sees it, so it has to learn that address, and
# this host is the only hop that sees it. The proxy's Service keeps the peer's address
# (externalTrafficPolicy Local): a node without a proxy pod fails the readiness check and gets
# no connection. In AWS an NLB with PROXY protocol v2 does the same.
#
# The listening address and the nodes change with a rebuild, so the configuration is written
# here on every run and checked by HAProxy before it is applied. A reload keeps open sessions.
#
#   DB_ENTRY_ADDRESS            the host's public IPv4 address
#   DB_ENTRY_CONTEXT            the kubectl context of the core cluster
#   DB_ENTRY_NODE_PORT          the proxy's node port for PostgreSQL
#   DB_ENTRY_HEALTH_NODE_PORT   the proxy's node port for /readyz
#   DB_ENTRY_CONFIG_DIR         where haproxy.cfg goes (default /etc/loop-runtime-db-entry)
#   DB_ENTRY_UNIT_DIR           where the unit goes (default /etc/systemd/system)
set -euo pipefail
: "${DB_ENTRY_ADDRESS:?}" "${DB_ENTRY_CONTEXT:?}" "${DB_ENTRY_NODE_PORT:?}" "${DB_ENTRY_HEALTH_NODE_PORT:?}"
conf="${DB_ENTRY_CONFIG_DIR:-/etc/loop-runtime-db-entry}"
units="${DB_ENTRY_UNIT_DIR:-/etc/systemd/system}"

# Workers only: the control plane runs no proxy pod and may not serve node ports.
mapfile -t nodes < <(kubectl --context "$DB_ENTRY_CONTEXT" get nodes -l '!node-role.kubernetes.io/control-plane' \
  -o jsonpath='{range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}' | sed '/^$/d')
if [ "${#nodes[@]}" -eq 0 ]; then
  echo "no worker node in $DB_ENTRY_CONTEXT to send 5432 to" >&2
  exit 1
fi

if ! command -v haproxy >/dev/null; then
  DEBIAN_FRONTEND=noninteractive apt-get install -y -q haproxy >/dev/null
  # The package's own unit would start on the distribution's configuration.
  systemctl disable --now haproxy.service >/dev/null 2>&1 || true
fi

# Per-source limits first, so the port never listens without them (db-entry.nft). They
# apply to the public address alone: the emulated RDS listens on 5432 too.
nft -D "db_entry_address=$DB_ENTRY_ADDRESS" -f "$(dirname "$0")/db-entry.nft"

install -d -m 0755 "$conf"
next="$conf/haproxy.cfg.next"
{
  cat <<CFG
# Written by infra/staging/edge/db-entry.sh; a rebuild or a deploy writes it again.
global
    log stdout format raw local0
    maxconn 8192

defaults
    mode tcp
    log global
    option tcplog
    option dontlognull
    timeout connect 5s
    # A pooled connection sits idle for hours; keepalives notice a peer that went away.
    timeout client 24h
    timeout server 24h
    option clitcpka
    option srvtcpka

frontend postgres
    bind ${DB_ENTRY_ADDRESS}:5432
    default_backend database_proxy

backend database_proxy
    balance leastconn
    option httpchk GET /readyz
    http-check expect status 200
    default-server inter 2s fall 2 rise 2
CFG
  i=0
  for node in "${nodes[@]}"; do
    i=$((i + 1))
    echo "    server node-$i $node:$DB_ENTRY_NODE_PORT check port $DB_ENTRY_HEALTH_NODE_PORT send-proxy-v2"
  done
} >"$next"
# Checked before it replaces the running one: a configuration HAProxy refuses never applies.
if ! haproxy -c -q -f "$next"; then
  echo "HAProxy refused the new configuration; the running one stays" >&2
  rm -f "$next"
  exit 1
fi
mv "$next" "$conf/haproxy.cfg"

cat >"$units/loop-runtime-db-entry.service" <<UNIT
# Written by infra/staging/edge/db-entry.sh.
[Unit]
Description=The public PostgreSQL entry of staging's customer databases
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/sbin/haproxy -Ws -f $conf/haproxy.cfg
ExecReload=/bin/kill -USR2 \$MAINPID
KillMode=mixed
Restart=always
Type=notify

[Install]
WantedBy=multi-user.target
UNIT
# The forwarder this replaces hid every client behind the host's address.
systemctl disable --now loop-runtime-db-entry.socket >/dev/null 2>&1 || true
rm -rf "$units/loop-runtime-db-entry.socket" "$units/loop-runtime-db-entry.socket.d" "$units/loop-runtime-db-entry.service.d"
systemctl daemon-reload
systemctl enable loop-runtime-db-entry.service >/dev/null
systemctl reload-or-restart loop-runtime-db-entry.service
echo "db entry: $DB_ENTRY_ADDRESS:5432 -> ${nodes[*]} on $DB_ENTRY_NODE_PORT (PROXY v2)"
