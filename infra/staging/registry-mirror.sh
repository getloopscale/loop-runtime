#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright 2025-2026 The LoopRuntime Authors
#
# Tells the staging nodes to ask a second registry for the platform images before the
# registry the charts name.
#
# The charts pull from ghcr.io. When a commit's images were built elsewhere (the company
# forge, while GitHub Actions cannot run), the nodes try that registry first, under the
# same image names, and fall back to the upstream for what it does not have. Nothing in
# a chart changes.
#
# The mirror is described by a file the host keeps (mode 0600), a JSON object:
#
#   {"upstream": "ghcr.io", "mirror": "git.example.com", "username": "...", "password": "..."}
#
# Without the file this script does nothing. A rebuild creates the nodes again, so `task
# staging:platform` runs this every time. containerd reads hosts.toml at each pull; no
# restart is needed. The credential goes to the node on stdin, never on a command line.
set -euo pipefail

MIRROR_FILE="${REGISTRY_MIRROR_FILE:-/etc/loop-runtime-staging/registry-mirror.json}"
NODE_PATTERN="${REGISTRY_MIRROR_NODE_PATTERN:-^eks-.*-loop-runtime-staging-.*-(control-plane|worker[0-9]*)$}"

log() { printf 'registry-mirror: %s\n' "$*" >&2; }

if [[ ! -f "$MIRROR_FILE" ]]; then
  log "no $MIRROR_FILE: the nodes pull from the registry the charts name"
  exit 0
fi
for key in upstream mirror username password; do
  [[ -n "$(jq -r --arg key "$key" '.[$key] // ""' "$MIRROR_FILE")" ]] \
    || { log "error: $MIRROR_FILE has no \"$key\""; exit 1; }
done
upstream=$(jq -r '.upstream' "$MIRROR_FILE")
mirror=$(jq -r '.mirror' "$MIRROR_FILE")

hosts_toml() {
  local basic
  basic=$(jq -j '"\(.username):\(.password)"' "$MIRROR_FILE" | base64 -w0)
  cat <<TOML
server = "https://$upstream"

[host."https://$mirror"]
  capabilities = ["pull", "resolve"]
  [host."https://$mirror".header]
    Authorization = "Basic $basic"
TOML
}

target="/etc/containerd/certs.d/$upstream/hosts.toml"
nodes=0
while read -r node; do
  [[ "$node" =~ $NODE_PATTERN ]] || continue
  hosts_toml | docker exec -i "$node" sh -c "umask 077 && mkdir -p '$(dirname "$target")' && cat > '$target'"
  nodes=$((nodes + 1))
done < <(docker ps --format '{{.Names}}')
log "$nodes node(s) try $mirror before $upstream"
