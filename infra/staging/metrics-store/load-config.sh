#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# load-config.sh, on the metrics store host: reads the store's configuration as a tar on its
# standard input (bundle.sh), checks it and loads it. A configuration promtool or amtool
# refuses changes nothing. The containers keep running: they reload.
#
# install.sh puts it in /opt/loop-runtime-metrics-store. It is the only command the staging
# host's key may run there, so it takes nothing from that host but these files: no
# compose.yaml, no credential and no link.
set -euo pipefail

DIR="${METRICS_STORE_DIR:-/opt/loop-runtime-metrics-store}"
fail() { echo "load-config.sh: $*" >&2; exit 1; }

# image_of <service>: the image compose.yaml pins for the service.
image_of() {
  local image
  image="$(awk -v svc="  $1:" '$0 == svc { found = 1; next } found && /^ *image: */ { sub(/^ *image: */, ""); print; exit }' "$DIR/compose.yaml")"
  [[ -n "$image" ]] || fail "no image for $1 in $DIR/compose.yaml"
  printf '%s' "$image"
}
prometheus_image="$(image_of prometheus)"
alertmanager_image="$(image_of alertmanager)"

staged="$(mktemp -d)"
trap 'rm -rf "$staged"' EXIT
tar -C "$staged" --no-same-owner --no-same-permissions -xf -
[[ -z "$(find "$staged" ! -type f ! -type d)" ]] || fail "the configuration holds something that is neither a file nor a directory; the store was not changed"
other="$(cd "$staged" && find . -type f | grep -vxE '\./(prometheus|alertmanager|blackbox)\.yml|\./rules/[A-Za-z0-9._-]+\.yml' || true)"
[[ -z "$other" ]] || fail "the configuration holds files the store does not take: ${other//$'\n'/ }; the store was not changed"
for name in prometheus.yml alertmanager.yml blackbox.yml; do
  [[ -s "$staged/$name" ]] || fail "the configuration has no $name; the store was not changed"
done
compgen -G "$staged/rules/*.yml" >/dev/null || fail "the configuration has no rules; the store was not changed"
chmod -R a+rX "$staged"

docker pull -q "$prometheus_image" >/dev/null
# check config also loads every rule file prometheus.yml names.
docker run --rm -v "$staged:/etc/prometheus:ro" --entrypoint promtool "$prometheus_image" check config /etc/prometheus/prometheus.yml >&2 \
  || fail "promtool refused the configuration or the rules; the store was not changed"
docker pull -q "$alertmanager_image" >/dev/null
docker run --rm -v "$staged:/etc/alertmanager:ro" --entrypoint amtool "$alertmanager_image" check-config /etc/alertmanager/alertmanager.yml >&2 \
  || fail "amtool refused the Alertmanager configuration; the store was not changed"

# Copied over the old files, not moved: the containers mount each file by its inode.
install -d -m 755 "$DIR/rules"
cp "$staged/prometheus.yml" "$staged/alertmanager.yml" "$staged/blackbox.yml" "$DIR/"
rm -f "$DIR"/rules/*.yml
cp "$staged"/rules/*.yml "$DIR/rules/"

# reload <name> <address> <path that answers once it is up>
reload() {
  for _ in $(seq 60); do
    curl -fs -o /dev/null "http://$2/-/$3" && break
    sleep 2
  done
  curl -fsS -o /dev/null -X POST "http://$2/-/reload" || fail "$1 did not load the new configuration"
}
reload Prometheus 10.77.0.1:9090 ready
reload Alertmanager 127.0.0.1:9093 ready
reload "the blackbox exporter" 127.0.0.1:9115 healthy
echo "load-config.sh: loaded $(find "$DIR/rules" -name '*.yml' | wc -l) rule files"
