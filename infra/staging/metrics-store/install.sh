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
# 2. The store: compose.yaml, prometheus.yml, the rule files render_rules.py writes and
#    the Alertmanager's configuration (infra/helm/monitoring/alertmanager.yml), in
#    /opt/loop-runtime-metrics-store, data in /var/lib/loop-runtime-metrics-store and
#    /var/lib/loop-runtime-alertmanager. promtool and amtool check them before the
#    running store sees them.
# 3. The Alertmanager's credentials, kept on the staging host only (mode 600): the
#    Resend key of /etc/loop-runtime-staging/resend.json, the one Kratos's courier sends
#    with, the ntfy topic of /etc/loop-runtime-staging/ntfy-alert-topic and the ping
#    address of the dead man's switch in /etc/loop-runtime-staging/deadmans-switch-url,
#    which the always-firing Watchdog alert reaches every minute. They go from
#    one host to the other through this machine's ssh pipes, never through a file here
#    and never printed, into /opt/loop-runtime-metrics-store/secrets (mode 600, the
#    container's user).
# 4. The staging host must reach the store through the tunnel, or the run fails.
# 5. The account loop-runtime-rules on the store, which every staging deploy uses to load its
#    commit's rules (push-rules.sh). It owns the rules directory and nothing else, has no
#    password, and its login shell is load-rules.sh. The store accepts for it one key, made
#    on the staging host (/etc/loop-runtime-staging/metrics-store-key), from the tunnel only.
#    root's keys do not change.
#
# Every step is idempotent, so the same command rebuilds a new store host and applies a
# change to compose.yaml, prometheus.yml or the other two configurations, which no deploy
# does. The staging rebuild does not touch either host's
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
# image_of <service>: the image compose.yaml pins for the service.
image_of() {
  local image
  image="$(awk -v svc="  $1:" '$0 == svc { found = 1; next } found && /^ *image: */ { sub(/^ *image: */, ""); print; exit }' "$HERE/compose.yaml")"
  [[ -n "$image" ]] || { echo "install.sh: no image for $1 in compose.yaml" >&2; exit 1; }
  printf '%s' "$image"
}
IMAGE="$(image_of prometheus)"
AM_IMAGE="$(image_of alertmanager)"
MONITORING="$HERE/../../helm/monitoring"

on() { local host="$1"; shift; ssh -o BatchMode=yes "$host" "$@"; }
wireguard() { local host="$1"; shift; on "$host" bash -s -- "$@" <"$HERE/wireguard.sh"; }

# Built before either host is touched, so a checkout that cannot build it changes nothing.
bundle="$(mktemp -d)"
trap 'rm -rf "$bundle"' EXIT
cp "$HERE/compose.yaml" "$HERE/prometheus.yml" "$MONITORING/alertmanager.yml" "$bundle/"
cp "$HERE/load-rules.sh" "$bundle/"
bash "$HERE/write-rules.sh" "$bundle/rules"
# The modules are the ones the blackbox exporter on core runs with.
python3 -I -c 'import sys, yaml; yaml.safe_dump(yaml.safe_load(open(sys.argv[1]))["config"], sys.stdout)' \
  "$MONITORING/../blackbox-exporter/values.yaml" >"$bundle/blackbox.yml"

echo "install.sh: WireGuard keys"
store_key="$(wireguard "$METRICS_STORE_SSH" pubkey)"
staging_key="$(wireguard "$STAGING_SSH" pubkey)"

echo "install.sh: WireGuard store end"
wireguard "$METRICS_STORE_SSH" store "$staging_key" "$STAGING_PUBLIC_IP"
echo "install.sh: WireGuard staging end"
wireguard "$STAGING_SSH" peer "$store_key" "$METRICS_STORE_PUBLIC_IP"

# Runs on the store host with the bundle as a tar on its standard input.
read -r -d '' store_script <<'REMOTE' || true
set -euo pipefail
dir="$1" data="$2" image="$3" am_image="$4" am_data="$5"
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
docker pull -q "$am_image" >/dev/null
if ! docker run --rm -v "$staged:/etc/alertmanager:ro" --entrypoint amtool "$am_image" check-config /etc/alertmanager/alertmanager.yml >&2; then
  echo "install.sh: amtool refused the Alertmanager configuration; the store was not changed" >&2
  exit 1
fi
install -d -m 755 "$dir" "$dir/rules"
install -d -m 755 -o 65534 -g 65534 "$data" "$am_data"
cp "$staged/compose.yaml" "$staged/prometheus.yml" "$staged/alertmanager.yml" "$staged/blackbox.yml" "$dir/"
chmod -R a+rX "$dir"
# The promtool of the Prometheus that runs here, for an account that may not use docker.
container="$(docker create "$image")"
docker cp -q "$container:/bin/promtool" "$dir/promtool.new"
docker rm "$container" >/dev/null
chown root:root "$dir/promtool.new"
chmod 755 "$dir/promtool.new"
mv -f "$dir/promtool.new" "$dir/promtool"
install -o root -g root -m 755 "$staged/load-rules.sh" "$dir/load-rules.sh.new"
mv -f "$dir/load-rules.sh.new" "$dir/load-rules.sh"
rules_user=loop-runtime-rules
id "$rules_user" >/dev/null 2>&1 || useradd --system --user-group --no-create-home --home-dir "/var/lib/$rules_user" --shell "$dir/load-rules.sh" "$rules_user"
# No password matches '*', and unlike a locked account sshd still takes its key.
usermod --password '*' --shell "$dir/load-rules.sh" "$rules_user"
# root owns the home and the key file, so the account cannot add a key.
install -d -o root -g root -m 755 "/var/lib/$rules_user" "/var/lib/$rules_user/.ssh"
chown -R "$rules_user:$rules_user" "$dir/rules"
# The credentials the previous step wrote stay readable by the container's user alone.
[[ -s "$dir/secrets/resend-api-key" && -s "$dir/secrets/ntfy-url" && -s "$dir/secrets/deadmans-switch-url" ]] || { echo "install.sh: the Alertmanager's credentials are missing in $dir/secrets" >&2; exit 1; }
chown -R 65534:65534 "$dir/secrets"
chmod 700 "$dir/secrets"
chmod 600 "$dir/secrets"/*
docker compose -f "$dir/compose.yaml" up -d --quiet-pull
# Loads the rules as a deploy does, and the reload takes prometheus.yml too.
tar -C "$staged/rules" -cf - . | (cd / && runuser -u "$rules_user" -- "$dir/load-rules.sh")
for _ in $(seq 30); do
  curl -fs -o /dev/null http://127.0.0.1:9093/-/ready && break
  sleep 2
done
curl -fsS -o /dev/null http://127.0.0.1:9093/-/ready
curl -fsS -o /dev/null -X POST http://127.0.0.1:9093/-/reload
for _ in $(seq 30); do
  curl -fs -o /dev/null http://127.0.0.1:9115/-/healthy && break
  sleep 2
done
curl -fsS -o /dev/null -X POST http://127.0.0.1:9115/-/reload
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
tar -C "$bundle" -cf - . | on "$METRICS_STORE_SSH" "bash -c $(printf '%q' "$store_script") install-store $DIR $DATA $IMAGE $AM_IMAGE $AM_DATA"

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

# On the store host, with that public key on standard input: the only key of the account.
read -r -d '' authorize_key <<'REMOTE' || true
set -euo pipefail
read -r type blob _
[[ "$type" == ssh-ed25519 && "$blob" =~ ^[A-Za-z0-9+/=]+$ ]] || { echo "install.sh: the staging host gave no ed25519 key" >&2; exit 1; }
file=/var/lib/loop-runtime-rules/.ssh/authorized_keys
printf 'restrict,from="10.77.0.2",command="load-rules" %s %s loop-runtime-staging-deploy\n' "$type" "$blob" >"$file.new"
chmod 644 "$file.new"
mv -f "$file.new" "$file"
REMOTE

echo "install.sh: the deploy's key to the store's rules"
on "$METRICS_STORE_SSH" cat /etc/ssh/ssh_host_ed25519_key.pub \
  | on "$STAGING_SSH" "bash -c $(printf '%q' "$deploy_key")" \
  | on "$METRICS_STORE_SSH" "bash -c $(printf '%q' "$authorize_key")"
echo "install.sh: done"
