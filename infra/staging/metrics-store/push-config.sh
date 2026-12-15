#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# push-config.sh, run on the staging host by deploy.sh: sends the checkout's configuration
# (bundle.sh) to the metrics store, which checks it and loads it (load-config.sh). Without
# this a merged alert rule was evaluated only once somebody ran install.sh (#599).
#
# The key is the one install.sh made for this host. The store accepts it from the tunnel
# only, and runs load-config.sh whatever command is asked for.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KEY_DIR="${METRICS_STORE_KEY_DIR:-/etc/loop-runtime-staging}"
STORE="${METRICS_STORE_ADDRESS:-10.77.0.1}"
key="$KEY_DIR/metrics-store-key"
known_hosts="$KEY_DIR/metrics-store-known-hosts"

if [[ ! -s "$key" || ! -s "$known_hosts" ]]; then
  echo "push-config.sh: $key or $known_hosts is missing: run infra/staging/metrics-store/install.sh once" >&2
  exit 1
fi

bundle="$(mktemp -d)"
trap 'rm -rf "$bundle"' EXIT
bash "$HERE/bundle.sh" "$bundle"
tar -C "$bundle" -cf - . | ssh -i "$key" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 \
  -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$known_hosts" "root@$STORE" load-config
