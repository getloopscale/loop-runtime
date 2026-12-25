#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# pins-pr.sh
#
# Keeps preprod's image pins from aging unnoticed. Run on develop's head after
# .github/workflows/release-artifacts.yml publishes images: images.sh --update moves each pin of
# this repository that has a newer build, and this script puts the change on the branch
# preprod-image-pins, rebuilt from develop's head each time, with one pull request to develop. A
# later publish replaces the branch, and the open pull request follows it, so there is never more
# than one.
#
# infra/tools/bot-pr.sh commits, pushes and opens the pull request; it needs what that script
# needs, and images.sh what images.sh needs.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

branch="${PINS_BRANCH:-preprod-image-pins}"
environment="infra/helmfile/environments/preprod.yaml"
images="${PREPROD_IMAGES_SCRIPT:-infra/preprod/images.sh}"

log() { printf 'pins-pr: %s\n' "$*" >&2; }

report="$(mktemp)"
trap 'rm -f "$report"' EXIT
# A failure here, an image nobody can read, stops the run before anything is pushed.
status=0
bash "$images" --update 2>"$report" || status=$?
cat "$report" >&2
(( status == 0 )) || exit "$status"
moved="$(grep ': pinned ' "$report" || true)"

if [[ -z "$moved" ]]; then
  log "no pin is behind"
  # bot-pr.sh finds nothing to commit and closes a pull request an earlier run left open.
  bash infra/tools/bot-pr.sh "$branch" "unused" "unused" "$environment"
  exit 0
fi

title="chore(preprod): pin the newest builds of this repository's images"
body="$(printf '%s\n\n%s\n\n%s\n%s\n' \
  "infra/preprod/pins-pr.sh moved these pins of $environment to the newest builds develop published:" \
  "${moved//preprod-images: /}" \
  "The CI gate runs images.sh on this change. Before the next preprod round, copy the new images to ECR with getloopscale/infra-live's preprod-images.yml, action copy." \
  "A later publish rebuilds this branch from develop and this pull request follows it.")"
bash infra/tools/bot-pr.sh "$branch" "$title" "$body" "$environment"
