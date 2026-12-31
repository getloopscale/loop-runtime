#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# host-secrets.sh: writes the secrets no script can generate, kept on the staging host only
# (mode 0600), into the emulator's Secrets Manager, which every rebuild empties.
#   ghcr-pull.json: {"username", "password"}, a classic token with read:packages for the
#   console's private images (aws.imagePullSecret).
#   resend.json: {"api-key"}, the Resend key Kratos's courier sends with (aws.resendSecret).
#   stripe.json: {"api-key", "webhook-secret", "price-starter", "price-pro", "price-team"},
#   Stripe test-mode keys and plan prices for loop-console (aws.stripeSecret).
#   github-app.json: {"app-id", "private-key", "webhook-secret", "client-id", "client-secret"},
#   the staging GitHub App loop-runtime-api deploys from (aws.githubAppSecret).
# `host-secrets.sh versions` prints the version ids each secret holds, never a value: the deploy
# hands it to on-change.sh as a probe, so a secret changed or removed outside the deploy is
# written again.
set -euo pipefail

names=(ghcr-pull resend stripe github-app)
kept_dir="${HOST_SECRETS_DIR:-/etc/loop-runtime-staging}"

if [[ "${1:-}" == versions ]]; then
  for name in "${names[@]}"; do
    printf '%s ' "$name"
    aws secretsmanager describe-secret --secret-id "loop-runtime/staging/$name" \
      --query 'VersionIdsToStages' --output json | jq -cS .
  done
  exit 0
fi

for name in "${names[@]}"; do
  kept="$kept_dir/$name.json"
  [ -f "$kept" ] || { echo "warning: no $kept, loop-runtime/staging/$name is not seeded" >&2; continue; }
  if aws secretsmanager describe-secret --secret-id "loop-runtime/staging/$name" >/dev/null 2>&1; then
    aws secretsmanager put-secret-value --secret-id "loop-runtime/staging/$name" --secret-string "file://$kept" >/dev/null
  else
    aws secretsmanager create-secret --name "loop-runtime/staging/$name" --kms-key-id alias/loop-runtime-staging \
      --secret-string "file://$kept" >/dev/null
  fi
done
