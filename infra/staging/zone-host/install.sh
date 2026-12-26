#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# install.sh: makes a second machine the zone host of one Availability Zone of the staging
# VPC, from a checkout of this repository on a machine that reaches both hosts as root over
# ssh. `task staging:zone-host` runs it with the values of taskfiles/staging.yml.
#
#   STAGING_SSH=loopzero-staging STAGING_PUBLIC_IP=<ip> \
#   ZONE_HOST_SSH=loop-runtime-staging-2 ZONE_HOST_PUBLIC_IP=<ip> ZONE=us-east-1c \
#   ZONE_GATEWAY=10.40.0.3 ZONE_IP_RANGE=10.40.255.192/27 VPC_CIDR=10.40.0.0/16 \
#   VPC_NETWORK_MTU=1370 DOCKER_CE_VERSION=<apt version> CONTAINERD_VERSION=<apt version> \
#     bash infra/staging/zone-host/install.sh
#
# 1. The zone host gets the staging host's Docker Engine and containerd versions, held, and
#    its kernel limits (infra/staging/sysctl/90-loop-runtime-staging.conf).
# 2. WireGuard on both (zone-host.sh link): each makes its own key and hands over only the
#    public half. The tunnel must carry a ping, or the run fails.
# 3. zone-host.sh and loop-runtime-zone-link.service on both, which keep the VXLAN on the
#    VPC's bridge. The staging host's bridge takes it only once its network has the MTU,
#    which the provisioner gives a network it creates.
# 4. The provisioner's access to the zone host's engine: a key made on the staging host, the
#    account loopscale-zone on the zone host that runs only `docker system dial-stdio`, the
#    zone host's ssh key pinned on the staging host, and the --zone-docker-hosts file. The
#    staging host must reach the engine through the tunnel, or the run fails.
#
# Every step is idempotent. The staging rebuild touches neither host's part. Nothing is
# written to /opt/staging-iac.
set -euo pipefail

: "${STAGING_SSH:?STAGING_SSH is not set: ssh destination of the staging host, as root}"
: "${STAGING_PUBLIC_IP:?STAGING_PUBLIC_IP is not set: the public IPv4 of the staging host}"
: "${ZONE_HOST_SSH:?ZONE_HOST_SSH is not set: ssh destination of the zone host, as root}"
: "${ZONE_HOST_PUBLIC_IP:?ZONE_HOST_PUBLIC_IP is not set: the public IPv4 of the zone host}"
: "${ZONE:?ZONE is not set: the Availability Zone whose nodes the zone host runs}"
: "${ZONE_GATEWAY:?ZONE_GATEWAY is not set: the address of the zone host on the VPC network}"
: "${ZONE_IP_RANGE:?ZONE_IP_RANGE is not set: the block the engine of the zone host hands out}"
: "${VPC_CIDR:?VPC_CIDR is not set}"
: "${VPC_NETWORK_MTU:?VPC_NETWORK_MTU is not set}"
: "${DOCKER_CE_VERSION:?DOCKER_CE_VERSION is not set: the apt version of docker-ce the staging host runs}"
: "${CONTAINERD_VERSION:?CONTAINERD_VERSION is not set: the apt version of containerd.io the staging host runs}"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# HOST_ROOT prefixes the hosts' paths, for the tests, which run the remote commands here.
R="${HOST_ROOT:-}"
LIB="$R/usr/local/lib/loop-runtime-staging"
UNITS="$R/etc/systemd/system"
UNIT=loop-runtime-zone-link.service
ZONE_ADDRESS=10.78.0.2

# on <host> <command> <args...>: runs one command there. ssh joins its arguments into one
# string that the remote shell parses again, so each is quoted for it.
on() { local host="$1"; shift; ssh -o BatchMode=yes "$host" "$(printf '%q ' "$@")"; }
# on_script <host> <script>: runs a shell script of this file there, as written.
on_script() { ssh -o BatchMode=yes "$1" "$2"; }
zone_host() { local host="$1"; shift; on "$host" bash -s -- "$@" <"$HERE/zone-host.sh"; }

# The versions must be the staging host's: one engine on both ends of a node group.
# shellcheck disable=SC2016 # ${Version} is dpkg-query's field, for the remote dpkg-query.
running="$(on "$STAGING_SSH" dpkg-query -W -f '${Version}' docker-ce)"
[[ $running == "$DOCKER_CE_VERSION" ]] ||
  { echo "install.sh: the staging host runs docker-ce $running, not DOCKER_CE_VERSION $DOCKER_CE_VERSION" >&2; exit 1; }

echo "install.sh: Docker Engine and kernel limits on the zone host"
zone_host "$ZONE_HOST_SSH" engine "$DOCKER_CE_VERSION" "$CONTAINERD_VERSION"
on_script "$ZONE_HOST_SSH" "cat >$R/etc/sysctl.d/90-loop-runtime-staging.conf && sysctl --quiet --system" \
  <"$HERE/../sysctl/90-loop-runtime-staging.conf"

echo "install.sh: WireGuard keys"
staging_key="$(zone_host "$STAGING_SSH" pubkey)"
zone_key="$(zone_host "$ZONE_HOST_SSH" pubkey)"
echo "install.sh: tunnel ends"
zone_host "$STAGING_SSH" link staging "$zone_key" "$ZONE_HOST_PUBLIC_IP" "$VPC_CIDR" "$VPC_NETWORK_MTU"
zone_host "$ZONE_HOST_SSH" link zone "$staging_key" "$STAGING_PUBLIC_IP" "$VPC_CIDR" "$VPC_NETWORK_MTU"
on "$STAGING_SSH" ping -c 3 -W 2 -q "$ZONE_ADDRESS" >/dev/null ||
  { echo "install.sh: the staging host does not reach $ZONE_ADDRESS through the tunnel" >&2; exit 1; }

echo "install.sh: the VXLAN keeper on both hosts"
for host in "$STAGING_SSH" "$ZONE_HOST_SSH"; do
  on_script "$host" "install -d -m 755 $LIB && cat >$LIB/zone-host.sh.new && chmod 755 $LIB/zone-host.sh.new && mv -f $LIB/zone-host.sh.new $LIB/zone-host.sh" \
    <"$HERE/zone-host.sh"
  on_script "$host" "cat >$UNITS/$UNIT && systemctl daemon-reload && systemctl enable --quiet $UNIT && systemctl restart $UNIT" \
    <"$HERE/../systemd/$UNIT"
done

echo "install.sh: the provisioner's access to the zone host's engine"
client_key="$(zone_host "$STAGING_SSH" client-key)"
zone_host "$ZONE_HOST_SSH" docker-access "$client_key"
host_key="$(on "$ZONE_HOST_SSH" cut -d ' ' -f1-2 "$R/etc/ssh/ssh_host_ed25519_key.pub")"
zone_host "$STAGING_SSH" engine-client "$ZONE" "$host_key" "$ZONE_GATEWAY" "$ZONE_IP_RANGE"
remote="$(on "$STAGING_SSH" docker --host "ssh://loopscale-zone@$ZONE_ADDRESS" version --format '{{.Server.Version}}')"
[[ $remote == "$(sed -E 's/^[0-9]+://; s/-.*//' <<<"$DOCKER_CE_VERSION")" ]] ||
  { echo "install.sh: the zone host's engine answers the staging host with version '$remote'" >&2; exit 1; }
echo "install.sh: zone $ZONE runs on the zone host's engine $remote, reached at ssh://loopscale-zone@$ZONE_ADDRESS"
