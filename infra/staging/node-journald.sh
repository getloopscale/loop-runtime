#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Caps the memory the journal of each staging node may hold.
#
# Every node is a kind container whose journal lives in /run, a tmpfs: what it keeps is
# host memory. journald's default cap there is a tenth of that tmpfs, 1.6 GB on the staging
# host, for each of the eleven nodes. containerd 2.2 in kindest/node v1.34 logs an error
# for each hugetlb cgroup file it cannot parse, about 1,100 lines a minute on a busy
# worker, so the journals grew by 0.2 GB an hour together and held 3.3 GB of the host's
# 31 GB by the end of 2026-12-11.
#
# The cap goes into a journald drop-in on each node. journald restarts only on a node
# whose drop-in changed, and the journal is then cut to the cap at once. A rebuild creates
# the nodes again. `task staging:platform` runs this through infra/staging/on-change.sh,
# which skips it while the node containers and the cap are those it last applied to:
# reaching thirteen nodes took 51 s of the deploy of 915a7b197 to change none.
#
# `node-journald.sh nodes` prints those containers, one ID and name a line, for on-change.sh.
set -euo pipefail

RUNTIME_MAX_USE="${NODE_JOURNALD_RUNTIME_MAX_USE:-64M}"
# Every node of every cluster is a container kind labels with its cluster.
NODE_LABEL="${NODE_JOURNALD_NODE_LABEL:-io.x-k8s.kind.cluster}"
DROPIN_DIR=/etc/systemd/journald.conf.d
DROPIN="$DROPIN_DIR/staging-memory.conf"

log() { printf 'node-journald: %s\n' "$*" >&2; }

if [[ "${1:-}" == nodes ]]; then
  docker ps --filter "label=$NODE_LABEL" --format '{{.ID}} {{.Names}}' | sort
  exit 0
fi

[[ "$RUNTIME_MAX_USE" =~ ^[1-9][0-9]*[KMG]$ ]] \
  || { log "error: NODE_JOURNALD_RUNTIME_MAX_USE is not a size such as 64M: $RUNTIME_MAX_USE"; exit 2; }

dropin() {
  cat <<CONF
# Written by infra/staging/node-journald.sh: the journal of a staging node is host memory.
[Journal]
RuntimeMaxUse=$RUNTIME_MAX_USE
CONF
}

# Runs on the node: replace the drop-in only when it differs, then restart journald and cut
# the journal to the cap.
apply="umask 022 && mkdir -p '$DROPIN_DIR' && cat > '$DROPIN.new' \
&& if cmp -s '$DROPIN.new' '$DROPIN'; then rm -f '$DROPIN.new'; echo unchanged; \
else mv '$DROPIN.new' '$DROPIN' && systemctl restart systemd-journald \
&& journalctl --rotate --vacuum-size='$RUNTIME_MAX_USE' >/dev/null 2>&1 && echo capped; fi"

nodes=0 capped=0
while read -r node; do
  [[ -n "$node" ]] || continue
  result=$(dropin | docker exec -i "$node" sh -c "$apply") \
    || { log "error: could not cap the journal of $node"; exit 1; }
  [[ "$result" == capped ]] && capped=$((capped + 1))
  nodes=$((nodes + 1))
done < <(docker ps --filter "label=$NODE_LABEL" --format '{{.Names}}')
(( nodes > 0 )) || { log "error: no container carries the label $NODE_LABEL: no node was configured"; exit 1; }
log "journal capped at $RUNTIME_MAX_USE on $nodes nodes ($capped changed)"
