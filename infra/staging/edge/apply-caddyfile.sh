#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Applies an edge Caddyfile to the running edge of staging: validates it with the
# environment and credentials loop-runtime-edge.service gives Caddy, installs it, and
# restarts the edge. A Caddyfile that does not validate is not installed, so the edge
# keeps serving the previous one.
#
# Usage: infra/staging/edge/apply-caddyfile.sh <Caddyfile>
#
# Needs what `task staging:edge` set up: /etc/loop-runtime-edge/edge.env, the route token
# and the apps certificate. deploy.sh runs this when a commit changes the Caddyfile.
set -euo pipefail

source_file="${1:?usage: apply-caddyfile.sh <Caddyfile>}"
EDGE_DIR="${EDGE_DIR:-/etc/loop-runtime-edge}"
CERT_DIR="${EDGE_CERT_DIR:-/var/lib/loop-runtime-edge-certificate/certificates}"

[[ -r "$EDGE_DIR/edge.env" ]] || { echo "no $EDGE_DIR/edge.env: run task staging:edge first" >&2; exit 1; }
# shellcheck source=/dev/null
domain=$(set -a; . "$EDGE_DIR/edge.env"; echo "${EDGE_APPS_DOMAIN:?edge.env sets no EDGE_APPS_DOMAIN}")

# Outside systemd there is no credentials directory, so the credentials are laid out as
# the unit's LoadCredential= lines lay them out.
creds=$(mktemp -d)
trap 'rm -rf "$creds"' EXIT
ln -s "$CERT_DIR/_.$domain.crt" "$creds/apps.crt"
ln -s "$CERT_DIR/_.$domain.key" "$creds/apps.key"
ln -s "$EDGE_DIR/route-token" "$creds/route-token"
# shellcheck source=/dev/null
(set -a; . "$EDGE_DIR/edge.env"; CREDENTIALS_DIRECTORY="$creds" caddy validate --config "$source_file" --adapter caddyfile >/dev/null)

install -m 0644 "$source_file" "$EDGE_DIR/Caddyfile"
systemctl restart loop-runtime-edge.service
echo "edge: applied $source_file"
