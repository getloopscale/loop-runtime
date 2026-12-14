#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# install.sh: builds or updates staging's metrics store, from a checkout of this
# repository on an operator's machine that reaches both hosts as root over ssh.
#
#   METRICS_STORE_SSH=root@<store host> METRICS_STORE_PUBLIC_IP=<its public IPv4> \
#   STAGING_SSH=loopzero-staging STAGING_PUBLIC_IP=<the staging host's public IPv4> \
#     bash infra/staging/metrics-store/install.sh
#
# 1. WireGuard on both hosts (wireguard.sh): each generates its own key and hands over
#    only the public half.
# 2. The store: compose.yaml, prometheus.yml and the rule files render_rules.py writes,
#    in /opt/loop-runtime-metrics-store, data in /var/lib/loop-runtime-metrics-store.
#    promtool checks the configuration and the rules before the running store sees them.
# 3. The staging host must reach the store through the tunnel, or the run fails.
#
# Every step is idempotent, so the same command rebuilds a new store host and applies a
# change to the rules or to compose.yaml. The staging rebuild does not touch either host's
# part: the clusters' agents find the store at the same address after every rebuild.
set -euo pipefail

: "${METRICS_STORE_SSH:?METRICS_STORE_SSH is not set: ssh destination of the store host, as root}"
: "${METRICS_STORE_PUBLIC_IP:?METRICS_STORE_PUBLIC_IP is not set: the public IPv4 of the store host, where the tunnel ends}"
: "${STAGING_SSH:?STAGING_SSH is not set: ssh destination of the staging host, as root}"
: "${STAGING_PUBLIC_IP:?STAGING_PUBLIC_IP is not set: the public IPv4 of the staging host, the only source the store accepts WireGuard from}"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DIR=/opt/loop-runtime-metrics-store
DATA=/var/lib/loop-runtime-metrics-store
IMAGE="$(sed -n 's/^ *image: *//p' "$HERE/compose.yaml")"
[[ -n "$IMAGE" ]] || { echo "install.sh: no image in compose.yaml" >&2; exit 1; }

on() { local host="$1"; shift; ssh -o BatchMode=yes "$host" "$@"; }
wireguard() { local host="$1"; shift; on "$host" bash -s -- "$@" <"$HERE/wireguard.sh"; }

echo "install.sh: WireGuard keys"
store_key="$(wireguard "$METRICS_STORE_SSH" pubkey)"
staging_key="$(wireguard "$STAGING_SSH" pubkey)"

echo "install.sh: WireGuard store end"
wireguard "$METRICS_STORE_SSH" store "$staging_key" "$STAGING_PUBLIC_IP"
echo "install.sh: WireGuard staging end"
wireguard "$STAGING_SSH" peer "$store_key" "$METRICS_STORE_PUBLIC_IP"

bundle="$(mktemp -d)"
trap 'rm -rf "$bundle"' EXIT
cp "$HERE/compose.yaml" "$HERE/prometheus.yml" "$bundle/"
python3 -I "$HERE/render_rules.py" "$bundle/rules"

# Runs on the store host with the bundle as a tar on its standard input.
read -r -d '' store_script <<'REMOTE' || true
set -euo pipefail
dir="$1" data="$2" image="$3"
staged="$(mktemp -d)"
trap 'rm -rf "$staged"' EXIT
tar -C "$staged" -xf -
chmod -R a+rX "$staged"
docker pull -q "$image" >/dev/null
# check config also loads every rule file prometheus.yml names.
if ! docker run --rm -v "$staged:/etc/prometheus:ro" --entrypoint promtool "$image" check config /etc/prometheus/prometheus.yml >&2; then
  echo "install.sh: promtool refused the configuration or the rules; the store was not changed" >&2
  exit 1
fi
install -d -m 755 "$dir" "$dir/rules"
install -d -m 755 -o 65534 -g 65534 "$data"
cp "$staged/compose.yaml" "$staged/prometheus.yml" "$dir/"
rm -f "$dir"/rules/*.yml
cp "$staged"/rules/*.yml "$dir/rules/"
chmod -R a+rX "$dir"
docker compose -f "$dir/compose.yaml" up -d --quiet-pull
for _ in $(seq 60); do
  curl -fs -o /dev/null http://10.77.0.1:9090/-/ready && break
  sleep 2
done
curl -fsS -o /dev/null http://10.77.0.1:9090/-/ready
curl -fsS -o /dev/null -X POST http://10.77.0.1:9090/-/reload
REMOTE

echo "install.sh: store files"
tar -C "$bundle" -cf - . | on "$METRICS_STORE_SSH" "bash -c $(printf '%q' "$store_script") install-store $DIR $DATA $IMAGE"

echo "install.sh: reaching the store from the staging host through the tunnel"
on "$STAGING_SSH" "for _ in \$(seq 15); do curl -fs -o /dev/null --max-time 5 http://10.77.0.1:9090/-/ready && exit 0; sleep 2; done; echo 'the staging host does not reach 10.77.0.1:9090' >&2; exit 1"
echo "install.sh: done"
