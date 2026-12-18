#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# grant-early-access.sh <context> <email>...: lets each address create an account on the
# console of the cluster <context>. The console runs with its early access gate on
# (EARLY_ACCESS_GATE, getloopscale/loop-console#844): a user with no team gets one only when
# the hex SHA-256 of their trimmed, lowercased address is in early_access_grants. The
# validation creates accounts, so it grants their addresses in the wave `validate`, with the
# console's own command, as an operator grants a wave. Only the hashes leave this host.
set -euo pipefail

context="${1:?usage: grant-early-access.sh <context> <email>...}"
shift
[ "$#" -gt 0 ] || { echo "grant-early-access.sh: no address to grant" >&2; exit 2; }

for email in "$@"; do
  printf '%s' "$email" | tr -d '[:space:]' | tr '[:upper:]' '[:lower:]' | sha256sum | cut -d' ' -f1
done | kubectl --context "$context" -n loop-runtime-system exec -i deploy/loop-console -- \
  /cloud-api grant-early-access validate -
