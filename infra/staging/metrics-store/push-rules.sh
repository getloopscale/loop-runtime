#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# push-rules.sh, run on the staging host by deploy.sh: sends the checkout's rule files to the
# metrics store, which checks them and loads them (load-rules.sh). Without this a merged alert
# was evaluated only once somebody ran install.sh (#599).
#
# The key is the one install.sh made for this host. It opens the store's rules account, which
# can do nothing but load rules. Everything else of the store changes through install.sh.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KEY_DIR="${METRICS_STORE_KEY_DIR:-/etc/loop-runtime-staging}"
key="$KEY_DIR/metrics-store-key"
known_hosts="$KEY_DIR/metrics-store-known-hosts"

if [[ ! -s "$key" || ! -s "$known_hosts" ]]; then
  echo "push-rules.sh: $key or $known_hosts is missing: run infra/staging/metrics-store/install.sh once" >&2
  exit 1
fi

rules="$(mktemp -d)"
trap 'rm -rf "$rules"' EXIT
bash "$HERE/write-rules.sh" "$rules"
tar -C "$rules" -cf - . | ssh -i "$key" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 \
  -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$known_hosts" loop-runtime-rules@10.77.0.1
# Loaded is not served: the deploy fails until the store reports every group it was sent.
python3 -I "$HERE/check-rules.py" "$rules" "${METRICS_STORE_URL:-http://10.77.0.1:9090}" "${METRICS_STORE_CHECK_SECONDS:-60}"
