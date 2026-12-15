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
# 2. The store: compose.yaml and the configuration bundle.sh writes, in
#    /opt/loop-runtime-metrics-store, data in /var/lib/loop-runtime-metrics-store and
#    /var/lib/loop-runtime-alertmanager. load-config.sh has promtool and amtool check the
#    configuration before the running store sees it.
# 3. The Alertmanager's credentials, kept on the staging host only (mode 600): the
#    Resend key of /etc/loop-runtime-staging/resend.json, the one Kratos's courier sends
#    with, the ntfy topic of /etc/loop-runtime-staging/ntfy-alert-topic and the ping
#    address of the dead man's switch in /etc/loop-runtime-staging/deadmans-switch-url,
#    which the always-firing Watchdog alert reaches every minute. They go from
#    one host to the other through this machine's ssh pipes, never through a file here
#    and never printed, into /opt/loop-runtime-metrics-store/secrets (mode 600, the
#    container's user).
# 4. The staging host must reach the store through the tunnel, or the run fails.
# 5. A key of the staging host's own (/etc/loop-runtime-staging/metrics-store-key, made
#    there), which the store accepts from the tunnel only and only to run load-config.sh.
#    With it every staging deploy loads its commit's configuration (push-config.sh).
#
# Every step is idempotent, so the same command rebuilds a new store host and applies a
# change to compose.yaml, which no deploy does. The staging rebuild does not touch either host's
# part: the clusters' agents find the store at the same address after every rebuild.
set -euo pipefail

: "${METRICS_STORE_SSH:?METRICS_STORE_SSH is not set: ssh destination of the store host, as root}"
: "${METRICS_STORE_PUBLIC_IP:?METRICS_STORE_PUBLIC_IP is not set: the public IPv4 of the store host, where the tunnel ends}"
: "${STAGING_SSH:?STAGING_SSH is not set: ssh destination of the staging host, as root}"
: "${STAGING_PUBLIC_IP:?STAGING_PUBLIC_IP is not set: the public IPv4 of the staging host, the only source the store accepts WireGuard from}"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DIR=/opt/loop-runtime-metrics-store
DATA=/var/lib/loop-runtime-metrics-store
AM_DATA=/var/lib/loop-runtime-alertmanager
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
bash "$HERE/bundle.sh" "$bundle/config"
cp "$HERE/compose.yaml" "$HERE/load-config.sh" "$bundle/"

# Runs on the store host with the bundle as a tar on its standard input.
read -r -d '' store_script <<'REMOTE' || true
set -euo pipefail
dir="$1" data="$2" am_data="$3"
staged="$(mktemp -d)"
trap 'rm -rf "$staged"' EXIT
tar -C "$staged" -xf -
install -d -m 755 "$dir" "$dir/rules"
install -d -m 755 -o 65534 -g 65534 "$data" "$am_data"
install -m 644 "$staged/compose.yaml" "$dir/compose.yaml"
install -m 755 "$staged/load-config.sh" "$dir/load-config.sh"
# The credentials the previous step wrote stay readable by the container's user alone.
[[ -s "$dir/secrets/resend-api-key" && -s "$dir/secrets/ntfy-url" && -s "$dir/secrets/deadmans-switch-url" ]] || { echo "install.sh: the Alertmanager's credentials are missing in $dir/secrets" >&2; exit 1; }
chown -R 65534:65534 "$dir/secrets"
chmod 700 "$dir/secrets"
chmod 600 "$dir/secrets"/*
# On a new host compose would make a directory of each file it mounts and does not find.
for name in prometheus.yml alertmanager.yml blackbox.yml; do
  [[ -e "$dir/$name" ]] || cp "$staged/config/$name" "$dir/$name"
done
docker compose -f "$dir/compose.yaml" up -d --quiet-pull
tar -C "$staged/config" -cf - . | "$dir/load-config.sh"
REMOTE

# Read on the staging host: the Resend key, the ntfy topic and the dead man's switch, one
# per line.
read -r -d '' read_credentials <<'REMOTE' || true
set -euo pipefail
key="$(jq -er '."api-key"' /etc/loop-runtime-staging/resend.json)"
topic="$(tr -d '[:space:]' </etc/loop-runtime-staging/ntfy-alert-topic)"
ping="$(tr -d '[:space:]' </etc/loop-runtime-staging/deadmans-switch-url)"
printf '%s\n%s\n%s\n' "$key" "$topic" "$ping"
REMOTE

# Written on the store host, from those three lines on its standard input.
read -r -d '' write_credentials <<'REMOTE' || true
set -euo pipefail
umask 077
dir="$1"
IFS= read -r key
IFS= read -r topic
IFS= read -r ping
[[ "$key" =~ ^re_[A-Za-z0-9_]+$ ]] || { echo "install.sh: the staging host's resend.json holds no Resend key" >&2; exit 1; }
[[ "$topic" =~ ^[A-Za-z0-9_-]{16,64}$ ]] || { echo "install.sh: the staging host's ntfy-alert-topic is not a topic of 16 to 64 letters, digits, - or _" >&2; exit 1; }
[[ "$ping" =~ ^https://[A-Za-z0-9.-]+/[A-Za-z0-9/_-]+$ ]] || { echo "install.sh: the staging host's deadmans-switch-url is not an https ping address" >&2; exit 1; }
install -d -m 700 "$dir/secrets"
printf '%s' "$ping" >"$dir/secrets/deadmans-switch-url"
printf '%s' "$key" >"$dir/secrets/resend-api-key"
printf 'https://ntfy.sh/%s?template=alertmanager&priority=high' "$topic" >"$dir/secrets/ntfy-url"
REMOTE

echo "install.sh: Alertmanager credentials"
on "$STAGING_SSH" "bash -c $(printf '%q' "$read_credentials")" | on "$METRICS_STORE_SSH" "bash -c $(printf '%q' "$write_credentials") write-credentials $DIR"

echo "install.sh: store files"
tar -C "$bundle" -cf - . | on "$METRICS_STORE_SSH" "bash -c $(printf '%q' "$store_script") install-store $DIR $DATA $AM_DATA"

echo "install.sh: reaching the store from the staging host through the tunnel"
on "$STAGING_SSH" "for _ in \$(seq 15); do curl -fs -o /dev/null --max-time 5 http://10.77.0.1:9090/-/ready && exit 0; sleep 2; done; echo 'the staging host does not reach 10.77.0.1:9090' >&2; exit 1"

# On the staging host, with the store's host key on standard input: prints the public half
# of the deploy's key, which it makes once.
read -r -d '' deploy_key <<'REMOTE' || true
set -euo pipefail
key=/etc/loop-runtime-staging/metrics-store-key
[[ -s "$key" ]] || ssh-keygen -q -t ed25519 -N '' -C loop-runtime-staging-deploy -f "$key" </dev/null
read -r type blob _
[[ "$type" == ssh-ed25519 && -n "$blob" ]] || { echo "install.sh: the store has no ed25519 host key" >&2; exit 1; }
printf '10.77.0.1 %s %s\n' "$type" "$blob" >/etc/loop-runtime-staging/metrics-store-known-hosts
cat "$key.pub"
REMOTE

# On the store host, with that public key on standard input: the one line of
# authorized_keys that names it.
read -r -d '' authorize_key <<'REMOTE' || true
set -euo pipefail
dir="$1"
read -r type blob _
[[ "$type" == ssh-ed25519 && "$blob" =~ ^[A-Za-z0-9+/=]+$ ]] || { echo "install.sh: the staging host gave no ed25519 key" >&2; exit 1; }
install -d -m 700 /root/.ssh
file=/root/.ssh/authorized_keys
touch "$file"
new="$(mktemp /root/.ssh/authorized_keys.XXXXXX)"
grep -v ' loop-runtime-staging-deploy$' "$file" >"$new" || true
printf 'restrict,from="10.77.0.2",command="%s/load-config.sh" %s %s loop-runtime-staging-deploy\n' "$dir" "$type" "$blob" >>"$new"
chmod 600 "$new"
mv -f "$new" "$file"
REMOTE

echo "install.sh: the deploy's key to the store"
on "$METRICS_STORE_SSH" cat /etc/ssh/ssh_host_ed25519_key.pub \
  | on "$STAGING_SSH" "bash -c $(printf '%q' "$deploy_key")" \
  | on "$METRICS_STORE_SSH" "bash -c $(printf '%q' "$authorize_key") authorize-key $DIR"
echo "install.sh: done"
