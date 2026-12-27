#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Builds the edge resolver of a checkout (api/cmd/edge-resolver) and runs it on this host as
# loop-runtime-edge-resolver.service, which the edge's Caddy asks which cell serves a custom
# domain (infra/staging/edge/Caddyfile). The binary and the unit are replaced, and the unit
# restarted, only when they changed or the unit is not running. It ends once the resolver has
# read the routes store: a resolver that cannot read it refuses every host, and the edge must
# not be pointed at it.
#
# Usage: infra/staging/edge/resolver.sh <checkout>
#
# Needs /etc/loop-runtime-edge/resolver.env, which `task staging:edge` writes. deploy.sh runs
# this on every deploy, so the resolver is the deployed commit's.
set -euo pipefail

checkout="${1:?usage: resolver.sh <checkout>}"
EDGE_DIR="${EDGE_DIR:-/etc/loop-runtime-edge}"
BIN="${EDGE_RESOLVER_BIN:-/usr/local/bin/loop-runtime-edge-resolver}"
UNIT_DIR="${EDGE_RESOLVER_UNIT_DIR:-/etc/systemd/system}"
SYSTEMCTL="${EDGE_RESOLVER_SYSTEMCTL:-systemctl}"
HEALTH_URL="${EDGE_RESOLVER_HEALTH_URL:-}"
HEALTH_SECONDS="${EDGE_RESOLVER_HEALTH_SECONDS:-90}"
unit=loop-runtime-edge-resolver.service

[[ -r "$EDGE_DIR/resolver.env" ]] || { echo "no $EDGE_DIR/resolver.env: run task staging:edge first" >&2; exit 1; }
if [[ -z "$HEALTH_URL" ]]; then
  # shellcheck source=/dev/null
  listen=$(set -a; . "$EDGE_DIR/resolver.env"; echo "${EDGE_RESOLVER_LISTEN:?resolver.env sets no EDGE_RESOLVER_LISTEN}")
  HEALTH_URL="http://$listen/healthz"
fi

build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT
(cd "$checkout/api" && GOWORK=off CGO_ENABLED=0 go build -buildvcs=false -trimpath -o "$build/edge-resolver" ./cmd/edge-resolver)

changed=false
if ! cmp -s "$build/edge-resolver" "$BIN"; then
  install -m 0755 "$build/edge-resolver" "$BIN"
  changed=true
fi
if ! cmp -s "$checkout/infra/staging/systemd/$unit" "$UNIT_DIR/$unit"; then
  install -m 0644 "$checkout/infra/staging/systemd/$unit" "$UNIT_DIR/$unit"
  "$SYSTEMCTL" daemon-reload
  changed=true
fi
"$SYSTEMCTL" enable "$unit" >/dev/null
if $changed || [[ "${EDGE_RESOLVER_RESTART:-}" == 1 ]] || ! "$SYSTEMCTL" is-active --quiet "$unit"; then
  "$SYSTEMCTL" restart "$unit"
fi

deadline=$((SECONDS + HEALTH_SECONDS))
until curl -fsS -o /dev/null --max-time 5 "$HEALTH_URL"; do
  if ((SECONDS >= deadline)); then
    echo "the edge resolver has not read the routes store within ${HEALTH_SECONDS}s ($HEALTH_URL); journalctl -u $unit says why" >&2
    exit 1
  fi
  sleep 2
done
echo "edge resolver: $HEALTH_URL answers"
