#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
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
# Every node of every cluster is a container kind labels with its cluster. A name does not
# tell: the emulator calls a worker after its instance id (eks-...-core-i-0000...).
NODE_LABEL="${REGISTRY_MIRROR_NODE_LABEL:-io.x-k8s.kind.cluster}"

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
  [[ -n "$node" ]] || continue
  hosts_toml | docker exec -i "$node" sh -c "umask 077 && mkdir -p '$(dirname "$target")' && cat > '$target'"
  nodes=$((nodes + 1))
done < <(docker ps --filter "label=$NODE_LABEL" --format '{{.Names}}')
(( nodes > 0 )) || { log "error: no container carries the label $NODE_LABEL: no node was configured"; exit 1; }
log "$nodes node(s) try $mirror before $upstream"
