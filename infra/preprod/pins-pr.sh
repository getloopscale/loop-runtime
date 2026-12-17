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
# Needs: git with a committer identity, gh with a token that may push and open pull requests (the
# GitHub App's, never a personal token) and what images.sh needs.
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

if git diff --quiet -- "$environment"; then
  log "no pin is behind"
  exit 0
fi

git switch -C "$branch"
git commit -q -m "chore(preprod): pin the newest builds of this repository's images" \
  -m "Moved by infra/preprod/pins-pr.sh after develop published:" -m "${moved//preprod-images: /}" \
  -- "$environment"
git push --force origin "HEAD:refs/heads/$branch"

open="$(gh pr list --head "$branch" --base develop --state open --json number --jq '.[0].number // empty')"
if [[ -n "$open" ]]; then
  log "updated #$open"
  exit 0
fi

body="$(printf '%s\n\n%s\n\n%s\n%s\n' \
  "infra/preprod/pins-pr.sh moved these pins of infra/helmfile/environments/preprod.yaml to the newest builds develop published:" \
  "${moved//preprod-images: /}" \
  "The CI gate runs images.sh on this change. Before the next preprod round, copy the new images to ECR with getloopscale/infra-live's preprod-images.yml, action copy." \
  "A later publish rebuilds this branch from develop and this pull request follows it.")"
gh pr create --base develop --head "$branch" \
  --title "chore(preprod): pin the newest builds of this repository's images" --body "$body"
