#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# zone-host.sh, run as root on the staging host or on a zone host: a second machine whose
# Docker engine runs the node containers of one Availability Zone of the emulator's VPC.
# install.sh runs it on both through ssh; nothing here is run by hand.
#
# The two hosts share the VPC's Docker network at layer 2: a WireGuard tunnel (wg-hosts)
# between their public addresses, and over it a VXLAN (vx-vpc) that each host attaches to
# its own bridge of the VPC's network. An instance on the zone host keeps its EC2 address
# and reaches the emulator, the control planes and the provisioner at the VPC's gateway on
# the staging host. MTU: 1500 on the hosts' links, 1420 inside WireGuard, and VXLAN takes 50
# more, so the VPC's network must be created with VPC_NETWORK_MTU (1370) on both hosts:
# attach refuses a bridge with another MTU instead of dropping every full-size packet.
#
#   zone-host.sh pubkey
#       Generates this host's WireGuard key once (/etc/wireguard/wg-hosts.key, mode 600,
#       never printed) and prints its public key.
#   zone-host.sh link <staging|zone> <peer-public-key> <peer-public-address> <vpc-cidr> <vpc-network-mtu>
#       This host's end of the tunnel (staging 10.78.0.1, zone 10.78.0.2). Accepts WireGuard
#       from the peer's public address only and VXLAN from the peer's tunnel address only.
#       Local processes not running as root may not send into the tunnel: the sandboxes'
#       rootless Docker on the staging host has no business on the other host. The match
#       names the other users, since `! --uid-owner 0` also matches the kernel's own
#       packets (ICMP replies, the VXLAN's outer packets), which have no owner. The VXLAN
#       socket listens on every address, so its port is dropped on every interface but the
#       tunnel: a frame from anywhere else would land on the VPC's bridge.
#   zone-host.sh attach
#       Attaches vx-vpc to the bridge of the Docker network whose subnet is the VPC's CIDR,
#       when that network exists and has the VPC's MTU. The rebuild makes the network again,
#       so loop-runtime-zone-link.service runs `watch`, which attaches on every new network.
#   zone-host.sh watch
#       attach, then again on every Docker network that is created.
#   zone-host.sh engine <docker-ce-version> <containerd-version>
#       On the zone host: Docker Engine from Docker's apt repository at the versions the
#       staging host runs, held there, and the kernel limits the staging host has.
#   zone-host.sh client-key
#       On the staging host: the key the provisioner reaches the zone host's engine with
#       (/etc/loop-runtime-staging/zone-host-docker-key, never printed); prints its public half.
#   zone-host.sh docker-access <client-public-key>
#       On the zone host: the account loopscale-zone, which takes that key from the staging
#       host's tunnel address only and runs nothing but `docker system dial-stdio`.
#   zone-host.sh engine-client <zone> <zone-host-key-line> <gateway> <ip-range>
#       On the staging host: the ssh client configuration for the zone host's engine (its host
#       key pinned), /etc/loop-runtime-staging/zone-docker-hosts.json, the provisioner's
#       --zone-docker-hosts, and zone-docker-hosts.env, which names it to the provisioner's unit.
#   zone-host.sh vpc-network-check <vpc-cidr> <vpc-network-mtu>
#       On the staging host, after the rebuild's Terraform: fails unless the VPC's Docker
#       network exists with the MTU, which the provisioner gives a network it creates.
#   zone-host.sh down
#       On the staging host, in `task staging:down`: removes the node containers and the VPC
#       networks the provisioner made on every zone host of zone-docker-hosts.json. The rebuild
#       hands out the same kind names and instance ids again, so a node left there would pass
#       for a node of the new cluster. A zone host that does not answer fails the rebuild.
#
# Every command is idempotent. HOST_ROOT prefixes every path, for the tests.
set -euo pipefail

ROOT="${HOST_ROOT:-}"
IFACE=wg-hosts
PORT=51821
STAGING_ADDRESS=10.78.0.1
ZONE_ADDRESS=10.78.0.2
WG_MTU=1420
VXLAN=vx-vpc
VNI=4240
VXLAN_PORT=4789
KEY="$ROOT/etc/wireguard/$IFACE.key"
CONF="$ROOT/etc/wireguard/$IFACE.conf"
STATE="$ROOT/etc/loop-runtime-staging/zone-link.env"
CLIENT_KEY="$ROOT/etc/loop-runtime-staging/zone-host-docker-key"
ZONE_FILE="$ROOT/etc/loop-runtime-staging/zone-docker-hosts.json"
ZONE_ENV="$ROOT/etc/loop-runtime-staging/zone-docker-hosts.env"
KNOWN_HOSTS="$ROOT/etc/loop-runtime-staging/zone-hosts.known_hosts"
SSH_CONFIG="$ROOT/etc/ssh/ssh_config.d/60-loop-runtime-zone-hosts.conf"
ZONE_USER=loopscale-zone
DOCKER_KEYRING="$ROOT/etc/apt/keyrings/docker.asc"
# Docker's release signing key (https://docs.docker.com/engine/install/ubuntu/).
DOCKER_KEY_FINGERPRINT=9DC858229FC7DD38854AE2D88D81803C0EBFCD88

fail() { echo "zone-host.sh: $*" >&2; exit 1; }
[[ $EUID -eq 0 || -n $ROOT ]] || fail "run as root"

valid_key() { [[ "$1" =~ ^[A-Za-z0-9+/]{42}[AEIMQUYcgkosw048]=$ ]] || fail "'$1' is not a WireGuard public key"; }
valid_ip() { [[ "$1" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] || fail "'$1' is not an IPv4 address"; }
valid_cidr() { [[ "$1" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]{1,2}$ ]] || fail "'$1' is not an IPv4 CIDR"; }
valid_mtu() {
  if [[ ! "$1" =~ ^[0-9]+$ ]] || (($1 < 1280 || $1 > WG_MTU - 50)); then
    fail "VPC network MTU '$1' does not fit in the tunnel (at most $((WG_MTU - 50)))"
  fi
}

ensure_wireguard() {
  if ! command -v wg >/dev/null; then
    apt-get update -qq >/dev/null
    DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l apt-get install -y -qq wireguard-tools >/dev/null
  fi
}

ensure_key() {
  install -d -m 700 "$(dirname "$KEY")"
  if [[ ! -s $KEY ]]; then
    (umask 077; wg genkey >"$KEY")
  fi
}

# apply <content>: writes the tunnel's configuration and (re)starts it when it changed.
apply() {
  local content="$1"
  if [[ -f $CONF ]] && [[ "$(cat "$CONF")" == "$content" ]] && systemctl is-active --quiet "wg-quick@$IFACE"; then
    return
  fi
  # Stopped with the configuration it started with, so its own PostDown lines remove its rules.
  if systemctl is-active --quiet "wg-quick@$IFACE"; then
    systemctl stop "wg-quick@$IFACE"
  fi
  (umask 077; printf '%s\n' "$content" >"$CONF")
  systemctl enable --quiet "wg-quick@$IFACE"
  systemctl start "wg-quick@$IFACE"
}

link() {
  [[ $# -eq 5 ]] || fail "usage: zone-host.sh link <staging|zone> <peer-public-key> <peer-public-address> <vpc-cidr> <vpc-network-mtu>"
  local role="$1" peer_key="$2" peer_ip="$3" cidr="$4" mtu="$5" self peer
  case "$role" in
    staging) self=$STAGING_ADDRESS peer=$ZONE_ADDRESS ;;
    zone) self=$ZONE_ADDRESS peer=$STAGING_ADDRESS ;;
    *) fail "role '$role' is neither staging nor zone" ;;
  esac
  valid_key "$peer_key"; valid_ip "$peer_ip"; valid_cidr "$cidr"; valid_mtu "$mtu"
  ensure_wireguard; ensure_key
  apply "[Interface]
Address = $self/30
ListenPort = $PORT
MTU = $WG_MTU
PostUp = wg set %i private-key $KEY
PostUp = iptables -I OUTPUT -o %i -m owner --uid-owner 1-4294967294 -j REJECT
PostUp = iptables -I INPUT -p udp --dport $VXLAN_PORT ! -i %i -j DROP
PostDown = iptables -D OUTPUT -o %i -m owner --uid-owner 1-4294967294 -j REJECT
PostDown = iptables -D INPUT -p udp --dport $VXLAN_PORT ! -i %i -j DROP

[Peer]
PublicKey = $peer_key
Endpoint = $peer_ip:$PORT
AllowedIPs = $peer/32
PersistentKeepalive = 25"
  ufw allow proto udp from "$peer_ip" to any port "$PORT" comment 'zone host wireguard' >/dev/null
  ufw allow in on "$IFACE" proto udp from "$peer" to "$self" port "$VXLAN_PORT" comment 'zone host vxlan' >/dev/null
  if [[ $role == zone ]]; then
    # The provisioner's ssh to the engine, ahead of any limit or source rule on port 22.
    ufw prepend allow in on "$IFACE" proto tcp from "$peer" to "$self" port 22 comment 'zone host engine over the tunnel' >/dev/null
  fi
  install -d -m 755 "$(dirname "$STATE")"
  printf 'LINK_SELF=%s\nLINK_PEER=%s\nVPC_CIDR=%s\nVPC_NETWORK_MTU=%s\n' "$self" "$peer" "$cidr" "$mtu" >"$STATE"
}

# vpc_bridge prints the bridge of the Docker network whose subnet is VPC_CIDR, and its MTU
# option, or nothing when there is no such network yet.
vpc_bridge() {
  local name subnets id bridge
  for name in $(docker network ls --filter driver=bridge --format '{{.Name}}'); do
    subnets="$(docker network inspect "$name" --format '{{range .IPAM.Config}}{{.Subnet}} {{end}}')"
    [[ " $subnets " == *" $VPC_CIDR "* ]] || continue
    id="$(docker network inspect "$name" --format '{{.Id}}')"
    bridge="$(docker network inspect "$name" --format '{{index .Options "com.docker.network.bridge.name"}}')"
    [[ -n $bridge && $bridge != "<no value>" ]] || bridge="br-${id:0:12}"
    printf '%s %s %s\n' "$name" "$bridge" "$(docker network inspect "$name" --format '{{index .Options "com.docker.network.driver.mtu"}}')"
    return
  done
}

attach() {
  [[ -s $STATE ]] || fail "$STATE is missing: run link first"
  # shellcheck disable=SC1090
  source "$STATE"
  local found name bridge mtu
  found="$(vpc_bridge)"
  if [[ -z $found ]]; then
    echo "zone-host.sh: no Docker network has the VPC's CIDR $VPC_CIDR yet; nothing to attach"
    return
  fi
  read -r name bridge mtu <<<"$found"
  [[ $mtu == "$VPC_NETWORK_MTU" ]] ||
    fail "network $name (bridge $bridge) has MTU '$mtu', not $VPC_NETWORK_MTU: its full-size packets would not cross the tunnel, so $VXLAN stays off it until the network is created again with the MTU"
  if ! ip link show "$VXLAN" >/dev/null 2>&1; then
    ip link add "$VXLAN" type vxlan id "$VNI" local "$LINK_SELF" remote "$LINK_PEER" dstport "$VXLAN_PORT" dev "$IFACE" ||
      fail "creating $VXLAN"
  fi
  ip link set "$VXLAN" mtu "$VPC_NETWORK_MTU" || fail "setting the MTU of $VXLAN"
  ip link set "$VXLAN" master "$bridge" || fail "putting $VXLAN on $bridge"
  ip link set "$VXLAN" up || fail "bringing $VXLAN up"
  echo "zone-host.sh: $VXLAN is on $bridge (network $name, MTU $mtu)"
}

# attach_reported: attach as its own process, so a refusal or a failed step stops that
# attach (errexit holds there, as it would not in a subshell under `if !`), goes to the
# journal, and leaves the watch running for the next network.
attach_reported() {
  # watch runs from the installed file (loop-runtime-zone-link.service), never from stdin.
  if ! bash "${BASH_SOURCE[0]}" attach; then
    echo "zone-host.sh: $VXLAN was not attached; waiting for the next network" >&2
  fi
}

watch() {
  # The stream starts from before the first attach, so a network created in between is
  # still seen. A network the rebuild makes again gets a new bridge; vx-vpc joins it as soon
  # as it is created. The unit restarts this when the Docker daemon restarts.
  local since
  since="$(date +%s)"
  attach_reported
  docker events --since "$since" --filter type=network --filter event=create --format '{{.Actor.ID}}' |
    while read -r _; do attach_reported; done
}

engine() {
  [[ $# -eq 2 ]] || fail "usage: zone-host.sh engine <docker-ce-version> <containerd-version>"
  local docker_version="$1" containerd_version="$2" codename fingerprint held pkg
  apt-get update -qq >/dev/null
  DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l apt-get install -y -qq ca-certificates curl gnupg wireguard-tools >/dev/null
  install -d -m 755 "$(dirname "$DOCKER_KEYRING")"
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o "$DOCKER_KEYRING.new"
  # awk reads to the end: leaving early would close the pipe on gpg, and pipefail would fail.
  fingerprint="$(gpg --with-colons --show-keys "$DOCKER_KEYRING.new" | awk -F: '$1 == "fpr" && !seen { print $10; seen = 1 }')"
  [[ $fingerprint == "$DOCKER_KEY_FINGERPRINT" ]] || fail "Docker's apt key has fingerprint '$fingerprint', not $DOCKER_KEY_FINGERPRINT"
  mv -f "$DOCKER_KEYRING.new" "$DOCKER_KEYRING"
  chmod a+r "$DOCKER_KEYRING"
  # shellcheck disable=SC1091
  codename="$(. "$ROOT/etc/os-release" && echo "$VERSION_CODENAME")"
  install -d -m 755 "$ROOT/etc/apt/sources.list.d"
  printf 'deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu %s stable\n' "$codename" \
    >"$ROOT/etc/apt/sources.list.d/docker.list"
  apt-get update -qq >/dev/null
  held="$(apt-mark showhold)"
  for pkg in docker-ce docker-ce-cli containerd.io; do
    if grep -qxF "$pkg" <<<"$held"; then apt-mark unhold "$pkg" >/dev/null; fi
  done
  DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l apt-get install -y -qq --allow-downgrades \
    "docker-ce=$docker_version" "docker-ce-cli=$docker_version" "containerd.io=$containerd_version" >/dev/null
  apt-mark hold docker-ce docker-ce-cli containerd.io >/dev/null
  systemctl enable --now --quiet docker
  [[ "$(docker version --format '{{.Server.Version}}')" == "$(sed -E 's/^[0-9]+://; s/-.*//' <<<"$docker_version")" ]] ||
    fail "the Docker Engine is not at $docker_version after the install"
}

client_key() {
  install -d -m 755 "$(dirname "$CLIENT_KEY")"
  if [[ ! -s $CLIENT_KEY ]]; then
    ssh-keygen -q -t ed25519 -N '' -C "loop-runtime-staging provisioner" -f "$CLIENT_KEY" >/dev/null
  fi
  cat "$CLIENT_KEY.pub"
}

docker_access() {
  [[ $# -eq 1 ]] || fail "usage: zone-host.sh docker-access <client-public-key>"
  [[ "$1" =~ ^ssh-ed25519\ [A-Za-z0-9+/]+=*( .*)?$ ]] || fail "the client key is not an ssh-ed25519 public key"
  local home="$ROOT/var/lib/$ZONE_USER"
  if ! id "$ZONE_USER" >/dev/null 2>&1; then
    useradd --system --user-group --no-create-home --home-dir "/var/lib/$ZONE_USER" --shell /bin/sh "$ZONE_USER"
  fi
  # No password matches '*'; the docker group is what dial-stdio needs.
  usermod --password '*' --append --groups docker "$ZONE_USER"
  # root owns the home and the key file, so the account cannot add a key or change the command.
  install -d -o root -g root -m 755 "$home" "$home/.ssh"
  printf 'restrict,from="%s",command="docker system dial-stdio" %s\n' "$STAGING_ADDRESS" "$1" >"$home/.ssh/authorized_keys.new"
  chmod 644 "$home/.ssh/authorized_keys.new"
  mv -f "$home/.ssh/authorized_keys.new" "$home/.ssh/authorized_keys"
}

engine_client() {
  [[ $# -eq 4 ]] || fail "usage: zone-host.sh engine-client <zone> <zone-host-key-line> <gateway> <ip-range>"
  local zone="$1" host_key="$2" gateway="$3" ip_range="$4"
  [[ "$zone" =~ ^[a-z]{2}-[a-z]+-[0-9][a-z]$ ]] || fail "'$zone' is not an Availability Zone"
  [[ "$host_key" =~ ^ssh-ed25519\ [A-Za-z0-9+/]+=*$ ]] || fail "the zone host's key is not an ssh-ed25519 host key"
  valid_ip "$gateway"; valid_cidr "$ip_range"
  [[ -s $CLIENT_KEY ]] || fail "$CLIENT_KEY is missing: run client-key first"
  install -d -m 755 "$(dirname "$SSH_CONFIG")" "$(dirname "$ZONE_FILE")"
  printf '%s %s\n' "$ZONE_ADDRESS" "$host_key" >"$KNOWN_HOSTS"
  # The provisioner's docker --host ssh:// runs ssh as root; this is the only host it reaches
  # so. Keepalives end a session the tunnel stopped carrying, and the provisioner's own
  # deadline ends the command.
  cat >"$SSH_CONFIG" <<EOF
Host $ZONE_ADDRESS
  User $ZONE_USER
  IdentityFile /etc/loop-runtime-staging/zone-host-docker-key
  IdentitiesOnly yes
  UserKnownHostsFile /etc/loop-runtime-staging/zone-hosts.known_hosts
  StrictHostKeyChecking yes
  BatchMode yes
  ServerAliveInterval 10
  ServerAliveCountMax 3
EOF
  python3 -I - "$zone" "ssh://$ZONE_USER@$ZONE_ADDRESS" "$gateway" "$ip_range" >"$ZONE_FILE.new" <<'PY'
import json, sys
zone, host, gateway, ip_range = sys.argv[1:]
json.dump({"zones": {zone: {"docker_host": host, "gateway": gateway, "ip_range": ip_range}}}, sys.stdout, indent=2)
print()
PY
  mv -f "$ZONE_FILE.new" "$ZONE_FILE"
  # Read by aws-emulator-eks.service: without the file the provisioner runs every node here.
  printf 'ZONE_DOCKER_HOSTS=/etc/loop-runtime-staging/zone-docker-hosts.json\n' >"$ZONE_ENV"
}

vpc_network_check() {
  [[ $# -eq 2 ]] || fail "usage: zone-host.sh vpc-network-check <vpc-cidr> <vpc-network-mtu>"
  VPC_CIDR="$1"
  local found name bridge mtu
  found="$(vpc_bridge)"
  [[ -n $found ]] || fail "no Docker network has the VPC's CIDR $VPC_CIDR after the infrastructure was applied"
  read -r name bridge mtu <<<"$found"
  [[ $mtu == "$2" ]] ||
    fail "network $name has MTU '$mtu', not VPC_NETWORK_MTU $2: the provisioner did not create it with --vpc-network-mtu, and a zone host's nodes would lose every full-size packet"
  echo "zone-host.sh: network $name has MTU $mtu"
}

# zone_engines prints the docker_host of every zone in zone-docker-hosts.json.
zone_engines() {
  [[ -s $ZONE_FILE ]] || return 0
  python3 -I - "$ZONE_FILE" <<'PY'
import json, sys
for zone in json.load(open(sys.argv[1]))["zones"].values():
    print(zone["docker_host"])
PY
}

down() {
  local engine containers networks
  for engine in $(zone_engines); do
    containers="$(docker --host "$engine" ps -aq --filter label=aws-emulator.instance-id)" ||
      fail "the zone host's engine $engine did not answer; its nodes would pass for the next cluster's"
    if [[ -n $containers ]]; then
      # shellcheck disable=SC2086 # one id per word
      docker --host "$engine" rm -f $containers >/dev/null
    fi
    networks="$(docker --host "$engine" network ls -q --filter label=aws-emulator.vpc-id)"
    for network in $networks; do
      docker --host "$engine" network rm "$network" >/dev/null
    done
    echo "zone-host.sh: $engine has no node and no VPC network left"
  done
}

cmd="${1:-}"
[[ $# -gt 0 ]] && shift
case "$cmd" in
  pubkey) ensure_wireguard; ensure_key; wg pubkey <"$KEY" ;;
  link) link "$@" ;;
  attach) attach ;;
  watch) watch ;;
  engine) engine "$@" ;;
  client-key) client_key ;;
  docker-access) docker_access "$@" ;;
  engine-client) engine_client "$@" ;;
  vpc-network-check) vpc_network_check "$@" ;;
  down) down ;;
  *) fail "usage: zone-host.sh <pubkey|link|attach|watch|engine|client-key|docker-access|engine-client|vpc-network-check|down> ..." ;;
esac
