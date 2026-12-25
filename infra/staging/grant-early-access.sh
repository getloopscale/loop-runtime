#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# grant-early-access.sh <context> <wave> <email>...: lets each address create an account on
# the console of the cluster <context>, in the early access wave <wave>. The console runs with
# its early access gate on (EARLY_ACCESS_GATE, getloopscale/loop-console#844): a user with no
# team gets one only when the hex SHA-256 of their trimmed, lowercased address is in
# early_access_grants. The wave decides the account's limits: the console's
# EARLY_ACCESS_FIRST_WAVE gets the first wave's (getloopscale/loop-console#879), any other
# wave the plan's. The validation grants its own identities in the wave `validate`, with the
# console's own command, as an operator grants a wave. Only the hashes leave this host. An
# address already granted keeps the wave it was granted in.
set -euo pipefail

usage="usage: grant-early-access.sh <context> <wave> <email>..."
context="${1:?$usage}"
wave="${2:?$usage}"
shift 2
# The console's CHECK on early_access_grants.wave.
[[ "$wave" =~ ^[a-z0-9][a-z0-9-]{0,62}$ ]] ||
  { echo "grant-early-access.sh: wave \"$wave\" must be 1 to 63 characters of a-z, 0-9 and '-', starting with a letter or digit" >&2; exit 2; }
[ "$#" -gt 0 ] || { echo "grant-early-access.sh: no address to grant" >&2; exit 2; }

for email in "$@"; do
  printf '%s' "$email" | tr -d '[:space:]' | tr '[:upper:]' '[:lower:]' | sha256sum | cut -d' ' -f1
done | kubectl --context "$context" -n loop-runtime-system exec -i deploy/loop-console -- \
  /cloud-api grant-early-access "$wave" -
