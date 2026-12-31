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
#       Local processes not running as root may not open a connection into the tunnel: the
#       sandboxes' rootless Docker on the staging host has no business on the other host. The
#       match names the other users, since `! --uid-owner 0` also matches the kernel's own
#       packets (ICMP replies, the VXLAN's outer packets), which have no owner, and only new
#       connections, so a service of another user that the peer connects to (the node
#       exporter) still answers. The VXLAN
#       socket listens on every address, so its port is dropped on every interface but the
#       tunnel: a frame from anywhere else would land on the VPC's bridge.
#   zone-host.sh attach
#       Attaches vx-vpc to the bridge of the Docker network whose subnet is the VPC's CIDR,
#       when that network exists and has the VPC's MTU. The rebuild makes the network again,
#       so loop-runtime-zone-link.service runs `watch`, which attaches on every new network.
#   zone-host.sh watch
#       attach, then again on every Docker network that is created.
#   zone-host.sh verify <vpc-cidr> <vpc-network-mtu>
#       On the staging host, after the rebuild's infrastructure: the zone host was installed,
#       the Docker network whose subnet is the VPC's CIDR has the MTU, and vx-vpc is on its
#       bridge, and a node container on each zone host reaches every service only the staging
#       host has (STAGING_HOST_SERVICES). Fails otherwise, so a rebuild never installs the
#       platform on a cell whose remote zone cannot reach it. Waits ZONE_VERIFY_SECONDS (60) for
#       the keeper's attach.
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
#       key pinned) and /etc/loop-runtime-staging/zone-docker-hosts.json, the provisioner's
#       --zone-docker-hosts.
#   zone-host.sh isolate
#       On the zone host: the cgroup every staging container there runs in, apart from what
#       else the machine runs. loopscale-staging.slice caps them (STAGING_SLICE_CPU_QUOTA of
#       the machine's CPU, memory reclaimed above STAGING_SLICE_MEMORY_HIGH and never more than
#       STAGING_SLICE_MEMORY_MAX) and gives them a low CPU and IO weight, and the Docker
#       engine's daemon.json puts every container it starts there (cgroup-parent), its other
#       keys kept. A running container moves only when it starts again, so this prints that
#       the engine must restart and does not restart it. Refuses the staging host.
#   zone-host.sh exporter
#       On the zone host: prometheus-node-exporter at NODE_EXPORTER_VERSION, listening on the
#       tunnel address alone and reached from the staging host's tunnel address alone, with
#       the pressure collector, so the staging host reads the zone host's CPU and memory
#       pressure (infra/staging/host2-gate.sh). Refuses the staging host.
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
# The metrics store's address in wg-metrics (metrics-store/wireguard.sh), a tunnel that ends
# on the staging host only.
METRICS_STORE_ADDRESS=10.77.0.1
# The emulator's Docker network and its gateway, where the emulator listens
# (systemd/aws-emulator.service): the AWS APIs and ECR on 9597, RDS on 5432 and ElastiCache on
# 6379. The whole network is the staging host's; the zone host has none of it.
EMULATOR_NETWORK=172.29.0.0/16
EMULATOR_ADDRESS=172.29.0.1
# What only the staging host has and the nodes use, in one place: the zone host routes these
# through the VPC's gateway (attach), and verify reaches these services from a node of the
# zone host. 172.17.0.0/16 is not here: each host has its own docker0 there, and no node uses
# the staging host's.
STAGING_HOST_ROUTES=("$METRICS_STORE_ADDRESS/32" "$EMULATOR_NETWORK")
STAGING_HOST_SERVICES=("$EMULATOR_ADDRESS:9597" "$EMULATOR_ADDRESS:5432" "$EMULATOR_ADDRESS:6379" "$METRICS_STORE_ADDRESS:9090")
KEY="$ROOT/etc/wireguard/$IFACE.key"
CONF="$ROOT/etc/wireguard/$IFACE.conf"
STATE="$ROOT/etc/loop-runtime-staging/zone-link.env"
CLIENT_KEY="$ROOT/etc/loop-runtime-staging/zone-host-docker-key"
ZONE_FILE="$ROOT/etc/loop-runtime-staging/zone-docker-hosts.json"
KNOWN_HOSTS="$ROOT/etc/loop-runtime-staging/zone-hosts.known_hosts"
SSH_CONFIG="$ROOT/etc/ssh/ssh_config.d/60-loop-runtime-zone-hosts.conf"
ZONE_USER=loopscale-zone
DOCKER_KEYRING="$ROOT/etc/apt/keyrings/docker.asc"
# Docker's release signing key (https://docs.docker.com/engine/install/ubuntu/).
DOCKER_KEY_FINGERPRINT=9DC858229FC7DD38854AE2D88D81803C0EBFCD88

# The staging containers' share of the zone host, which also runs the single host production
# (infra/prod-host): 4 of its 8 CPUs and 14 of its 31 GiB at most, so production keeps the
# rest whatever a validate does there.
STAGING_SLICE=loopscale-staging.slice
STAGING_SLICE_CPU_QUOTA=400%
STAGING_SLICE_MEMORY_HIGH=12G
STAGING_SLICE_MEMORY_MAX=14G
STAGING_SLICE_WEIGHT=50
DOCKER_DAEMON_JSON="$ROOT/etc/docker/daemon.json"
# Ubuntu 24.04's package (apt-cache policy prometheus-node-exporter, 2026-12-31).
NODE_EXPORTER_VERSION=1.7.0-1ubuntu0.3
NODE_EXPORTER_PORT=9100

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
PostUp = iptables -I OUTPUT -o %i -m conntrack --ctstate NEW -m owner --uid-owner 1-4294967294 -j REJECT
PostUp = iptables -I INPUT -p udp --dport $VXLAN_PORT ! -i %i -j DROP
PostDown = iptables -D OUTPUT -o %i -m conntrack --ctstate NEW -m owner --uid-owner 1-4294967294 -j REJECT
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
  if [[ $LINK_SELF == "$ZONE_ADDRESS" ]]; then
    route_staging_host "$bridge"
  fi
}

# route_staging_host <bridge>: on the zone host, the nodes' traffic to what only the staging
# host has (STAGING_HOST_ROUTES) goes to the VPC's gateway on the staging host, over the VPC's
# network. The nodes' gateway here is this host's bridge, whose own route to those addresses
# leads to the internet: the Prometheus agent of a cell node on this host timed out on every
# remote write (#1869), and the image policy webhook on every pull of the image's manifest
# from ECR (#1873). The staging host has the emulator's network itself and routes the metrics
# store into wg-metrics, masquerading as it does for its own nodes. The VPC's gateway is the
# first address of its CIDR, as in AWS.
route_staging_host() {
  local bridge="$1" network a b c d gateway prefix
  network="${VPC_CIDR%/*}"
  IFS=. read -r a b c d <<<"$network"
  gateway="$a.$b.$c.$((d + 1))"
  for prefix in "${STAGING_HOST_ROUTES[@]}"; do
    ip route replace "$prefix" via "$gateway" dev "$bridge" ||
      fail "routing $prefix through the staging host"
    echo "zone-host.sh: $prefix is reached through $gateway, the staging host"
  done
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

verify() {
  [[ $# -eq 2 ]] || fail "usage: zone-host.sh verify <vpc-cidr> <vpc-network-mtu>"
  VPC_CIDR="$1"
  local want_mtu="$2" deadline found name bridge mtu master
  [[ -s $ZONE_FILE ]] ||
    fail "$ZONE_FILE is missing: the provisioner has no zone host; run task staging:zone-host"
  deadline=$((SECONDS + ${ZONE_VERIFY_SECONDS:-60}))
  while :; do
    found="$(vpc_bridge)"
    master=""
    if [[ -n $found ]]; then
      read -r name bridge mtu <<<"$found"
      # ip fails while vx-vpc does not exist, which is "on no bridge", not an error of verify.
      master="$(ip -o link show dev "$VXLAN" 2>/dev/null | sed -nE 's/.* master ([^ ]+) .*/\1/p' || true)"
      [[ $mtu == "$want_mtu" && $master == "$bridge" ]] && break
    fi
    ((SECONDS < deadline)) || break
    sleep 2
  done
  [[ -n $found ]] || fail "no Docker network has the VPC's CIDR $VPC_CIDR"
  [[ $mtu == "$want_mtu" ]] ||
    fail "network $name (bridge $bridge) has MTU '$mtu', not $want_mtu: the provisioner did not create it with --vpc-network-mtu"
  [[ $master == "$bridge" ]] ||
    fail "$VXLAN is on '${master:-no bridge}', not $bridge of network $name: see journalctl -u loop-runtime-zone-link"
  echo "zone-host.sh: network $name has MTU $mtu and $VXLAN is on $bridge"
  verify_reach "$deadline"
}

# verify_reach <deadline>: from a node container on each zone host's engine, every service of
# STAGING_HOST_SERVICES accepts a TCP connection, retried until the deadline for the keeper's
# attach. A route missing on a zone host is found here, by the rebuild, and not by a journey
# whose pod landed there (#1869, #1873).
verify_reach() {
  local deadline="$1" engine node service missing
  while read -r engine; do
    [[ -n $engine ]] || continue
    while :; do
      node="$(docker --host "$engine" ps --filter label=io.x-k8s.kind.role --format '{{.Names}}' | head -n 1)"
      missing=()
      if [[ -n $node ]]; then
        for service in "${STAGING_HOST_SERVICES[@]}"; do
          docker --host "$engine" exec "$node" timeout 5 bash -c "exec 3<>/dev/tcp/${service%:*}/${service##*:}" 2>/dev/null ||
            missing+=("$service")
        done
        ((${#missing[@]} == 0)) && break
      fi
      ((SECONDS < deadline)) || break
      sleep 2
    done
    [[ -n $node ]] || fail "no node container runs on the zone host's engine $engine to reach the staging host from"
    ((${#missing[@]} == 0)) ||
      fail "node $node on $engine does not reach ${missing[*]}: the zone host's route to the staging host is missing (zone-host.sh attach)"
    echo "zone-host.sh: node $node on $engine reaches ${STAGING_HOST_SERVICES[*]}"
  done < <(python3 -I -c 'import json,sys; [print(z["docker_host"]) for z in json.load(open(sys.argv[1])).get("zones", {}).values()]' "$ZONE_FILE")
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
}

# zone_host_only: fails unless link made this machine the zone end of the tunnel.
zone_host_only() {
  [[ -s $STATE ]] || fail "$STATE is missing: run link first"
  # shellcheck disable=SC1090
  source "$STATE"
  [[ $LINK_SELF == "$ZONE_ADDRESS" ]] || fail "this is the staging end of the tunnel ($LINK_SELF): $1 runs on the zone host only"
}

isolate() {
  [[ $# -eq 0 ]] || fail "usage: zone-host.sh isolate"
  zone_host_only isolate
  install -d -m 755 "$ROOT/etc/systemd/system" "$(dirname "$DOCKER_DAEMON_JSON")"
  cat >"$ROOT/etc/systemd/system/$STAGING_SLICE" <<EOF
# Written by infra/staging/zone-host/zone-host.sh isolate: every staging container on this
# machine, through the Docker engine's cgroup-parent.
[Unit]
Description=LoopScale staging containers on the zone host

[Slice]
CPUQuota=$STAGING_SLICE_CPU_QUOTA
CPUWeight=$STAGING_SLICE_WEIGHT
MemoryHigh=$STAGING_SLICE_MEMORY_HIGH
MemoryMax=$STAGING_SLICE_MEMORY_MAX
IOWeight=$STAGING_SLICE_WEIGHT
EOF
  python3 -I - "$DOCKER_DAEMON_JSON" "$STAGING_SLICE" <<'PYEOF' || fail "cannot write $DOCKER_DAEMON_JSON"
import json, os, sys
path, parent = sys.argv[1:]
config = {}
if os.path.exists(path):
    with open(path) as f:
        text = f.read().strip()
    if text:
        config = json.loads(text)
if not isinstance(config, dict):
    sys.exit(f"{path} does not hold a JSON object")
config["cgroup-parent"] = parent
with open(path + ".new", "w") as f:
    json.dump(config, f, indent=2, sort_keys=True)
    f.write("\n")
os.replace(path + ".new", path)
PYEOF
  systemctl daemon-reload
  systemctl start "$STAGING_SLICE"
  echo "zone-host.sh: $STAGING_SLICE is in place; the engine puts containers there from its next start (systemctl restart docker, then start the node containers again)"
}

exporter() {
  [[ $# -eq 0 ]] || fail "usage: zone-host.sh exporter"
  zone_host_only exporter
  DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l apt-get install -y -qq "prometheus-node-exporter=$NODE_EXPORTER_VERSION" >/dev/null ||
    fail "cannot install prometheus-node-exporter $NODE_EXPORTER_VERSION"
  install -d -m 755 "$ROOT/etc/default" "$ROOT/etc/systemd/system/prometheus-node-exporter.service.d"
  printf 'ARGS="--web.listen-address=%s:%s --collector.disable-defaults --collector.pressure --collector.time --collector.loadavg --collector.meminfo --collector.cpu --collector.diskstats"\n' \
    "$ZONE_ADDRESS" "$NODE_EXPORTER_PORT" >"$ROOT/etc/default/prometheus-node-exporter"
  # The listen address exists only once the tunnel is up.
  cat >"$ROOT/etc/systemd/system/prometheus-node-exporter.service.d/50-zone-tunnel.conf" <<EOF
[Unit]
Requires=wg-quick@$IFACE.service
After=wg-quick@$IFACE.service

[Service]
Restart=on-failure
RestartSec=5
EOF
  ufw allow in on "$IFACE" proto tcp from "$STAGING_ADDRESS" to "$ZONE_ADDRESS" port "$NODE_EXPORTER_PORT" comment 'zone host pressure for the staging host' >/dev/null
  systemctl daemon-reload
  systemctl enable --quiet prometheus-node-exporter
  systemctl restart prometheus-node-exporter
}

cmd="${1:-}"
[[ $# -gt 0 ]] && shift
case "$cmd" in
  pubkey) ensure_wireguard; ensure_key; wg pubkey <"$KEY" ;;
  link) link "$@" ;;
  attach) attach ;;
  verify) verify "$@" ;;
  watch) watch ;;
  engine) engine "$@" ;;
  client-key) client_key ;;
  docker-access) docker_access "$@" ;;
  engine-client) engine_client "$@" ;;
  isolate) isolate "$@" ;;
  exporter) exporter "$@" ;;
  *) fail "usage: zone-host.sh <pubkey|link|attach|watch|engine|client-key|docker-access|engine-client|isolate|exporter> ..." ;;
esac
