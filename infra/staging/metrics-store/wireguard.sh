#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# wireguard.sh, run as root on one end of the tunnel between the staging host and the
# metrics store host. install.sh runs it on both through ssh.
#
#   wireguard.sh pubkey
#       Generates this host's private key once (/etc/wireguard/wg-metrics.key, mode 600,
#       never printed) and prints its public key.
#   wireguard.sh store <peer-public-key> <peer-public-address>
#       The store end, 10.77.0.1. Accepts WireGuard from the staging host's public
#       address only, and the Prometheus port from the tunnel only.
#   wireguard.sh peer <store-public-key> <store-public-address>
#       The staging end, 10.77.0.2. The clusters' pods reach the store through their
#       node, a container on the emulator's VPC network (10.40.0.0/16, infra-live
#       networking/vpc), which this host routes into the tunnel and masquerades
#       (Docker's own rule for that network). Nothing else enters the tunnel: the
#       containers of the other Docker networks are refused, and so is every local
#       process not running as root, such as the rootless Docker the sandboxes run in,
#       whose traffic leaves from this host itself. The rule names those users rather
#       than `! --uid-owner 0`, which also matches the kernel's own packets: they have no
#       owner, like an echo reply or the ACK and RST of a socket in TIME_WAIT or already
#       closed, so the inverted match rejected the store's ping and the end of every
#       connection this host closed first.
#
# The configuration carries no secret: wg-quick reads the private key from its file.
# Running it again changes nothing unless the configuration differs, and then restarts
# the interface. HOST_ROOT prefixes every path it reads or writes, for the tests; the
# configuration still names the host's own paths.
set -euo pipefail

IFACE=wg-metrics
PORT=51820
STORE_ADDRESS=10.77.0.1
PEER_ADDRESS=10.77.0.2
STORE_PROMETHEUS_PORT=9090
CLUSTER_SOURCE_CIDR="${CLUSTER_SOURCE_CIDR:-10.40.0.0/16}"
KEY=/etc/wireguard/$IFACE.key
ROOT="${HOST_ROOT:-}"
CONF="$ROOT/etc/wireguard/$IFACE.conf"

fail() { echo "wireguard.sh: $*" >&2; exit 1; }
[[ $EUID -eq 0 || -n $ROOT ]] || fail "run as root"

ensure_tools() {
  if ! command -v wg >/dev/null; then
    apt-get update -qq >/dev/null
    DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l apt-get install -y -qq wireguard-tools >/dev/null
  fi
}

ensure_key() {
  install -d -m 700 "$ROOT/etc/wireguard"
  if [[ ! -s $ROOT$KEY ]]; then
    (umask 077; wg genkey >"$ROOT$KEY")
  fi
}

valid_key() { [[ "$1" =~ ^[A-Za-z0-9+/]{42}[AEIMQUYcgkosw048]=$ ]] || fail "'$1' is not a WireGuard public key"; }
valid_ip() { [[ "$1" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] || fail "'$1' is not an IPv4 address"; }

# apply <content>: writes the configuration and (re)starts the interface when it changed.
apply() {
  local content="$1"
  if [[ -f $CONF ]] && [[ "$(cat "$CONF")" == "$content" ]] && systemctl is-active --quiet "wg-quick@$IFACE"; then
    return
  fi
  # wg-quick down runs the PostDown lines of the file on disk, so the interface stops with
  # the configuration it started with, which removes its own rules, before the new one is
  # written. A restart after the write would leave the old rules and remove the new ones.
  if systemctl is-active --quiet "wg-quick@$IFACE"; then
    systemctl stop "wg-quick@$IFACE"
  fi
  (umask 077; printf '%s\n' "$content" >"$CONF")
  systemctl enable --quiet "wg-quick@$IFACE"
  systemctl start "wg-quick@$IFACE"
}

cmd="${1:-}"
case "$cmd" in
  pubkey)
    ensure_tools
    ensure_key
    wg pubkey <"$ROOT$KEY"
    ;;
  store)
    [[ $# -eq 3 ]] || fail "usage: wireguard.sh store <peer-public-key> <peer-public-address>"
    valid_key "$2"; valid_ip "$3"
    ensure_tools; ensure_key
    apply "[Interface]
Address = $STORE_ADDRESS/32
ListenPort = $PORT
PostUp = wg set %i private-key $KEY

[Peer]
PublicKey = $2
AllowedIPs = $PEER_ADDRESS/32"
    ufw allow proto udp from "$3" to any port "$PORT" comment 'metrics-store wireguard' >/dev/null
    ufw allow in on "$IFACE" proto tcp from "$PEER_ADDRESS" to "$STORE_ADDRESS" port "$STORE_PROMETHEUS_PORT" comment 'metrics-store prometheus' >/dev/null
    ;;
  peer)
    [[ $# -eq 3 ]] || fail "usage: wireguard.sh peer <store-public-key> <store-public-address>"
    valid_key "$2"; valid_ip "$3"
    ensure_tools; ensure_key
    # DOCKER-USER runs before Docker's own forwarding rules, which accept anything a
    # Docker network sends out. Docker keeps the chain and its rules when it restarts.
    apply "[Interface]
Address = $PEER_ADDRESS/32
PostUp = wg set %i private-key $KEY
PostUp = iptables -N DOCKER-USER 2>/dev/null || true
PostUp = iptables -I DOCKER-USER -o %i ! -s $CLUSTER_SOURCE_CIDR -j REJECT
PostUp = iptables -I OUTPUT -o %i -m owner --uid-owner 1-4294967294 -j REJECT
PostDown = iptables -D DOCKER-USER -o %i ! -s $CLUSTER_SOURCE_CIDR -j REJECT
PostDown = iptables -D OUTPUT -o %i -m owner --uid-owner 1-4294967294 -j REJECT

[Peer]
PublicKey = $2
Endpoint = $3:$PORT
AllowedIPs = $STORE_ADDRESS/32
PersistentKeepalive = 25"
    ;;
  *)
    fail "usage: wireguard.sh <pubkey|store|peer> ..."
    ;;
esac
