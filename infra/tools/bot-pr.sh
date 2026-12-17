#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# bot-pr.sh <branch> <title> <body> <path>...
#
# Keeps one pull request to develop open with a change a workflow made to <path>s: the change is
# committed on <branch>, rebuilt from the commit checked out each time, and pushed with --force,
# so a later run replaces the branch and the open pull request follows it. When the paths did
# not change, develop already has what an open pull request on <branch> proposes: it is closed
# with a comment and its branch deleted.
#
# Used by infra/preprod/pins-pr.sh (preprod's image pins), chart-mirror.yml (preprod's chart
# digests) and drill-postgres-pin.yml (the gitea-restore drill's PostgreSQL image). Needs gh with
# GH_TOKEN, a token that may push and open pull requests: the GitHub App's, never a personal
# token, and not GITHUB_TOKEN, whose pull requests start no workflow.
# With BOT_SLUG (the App's slug) and REPOSITORY (owner/name) set, it commits as the App's bot
# user and pushes with GH_TOKEN; without them, with the checkout's own identity and remote.
set -euo pipefail

usage="usage: $0 <branch> <title> <body> <path>..."
branch="${1:?$usage}" title="${2:?$usage}" body="${3:?$usage}"
shift 3
(( $# > 0 )) || { echo "$usage" >&2; exit 2; }

log() { printf 'bot-pr: %s\n' "$*" >&2; }

open_pr() { gh pr list --head "$branch" --base develop --state open --json number --jq '.[0].number // empty'; }

if git diff --quiet -- "$@"; then
  log "nothing changed in $*"
  stale="$(open_pr)"
  if [[ -n "$stale" ]]; then
    gh pr close "$stale" --delete-branch \
      --comment "Closed by bot-pr.sh: $(git rev-parse --short HEAD 2>/dev/null || echo 'develop') already has $*, so this pull request has nothing left to change."
    log "closed #$stale, which develop no longer needs"
  fi
  exit 0
fi

if [[ -n "${BOT_SLUG:-}" ]]; then
  : "${REPOSITORY:?REPOSITORY (owner/name) is required with BOT_SLUG}"
  user_id="$(curl -fsSL -H "Authorization: Bearer ${GH_TOKEN:?}" \
    "https://api.github.com/users/${BOT_SLUG}%5Bbot%5D" | jq -r .id)"
  git config user.name "${BOT_SLUG}[bot]"
  git config user.email "${user_id}+${BOT_SLUG}[bot]@users.noreply.github.com"
  git remote set-url origin "https://x-access-token:${GH_TOKEN}@github.com/${REPOSITORY}.git"
fi

git switch -C "$branch"
git commit -q -m "$title" -m "$body" -- "$@"
git push --force origin "HEAD:refs/heads/$branch"

open="$(open_pr)"
if [[ -n "$open" ]]; then
  log "updated #$open"
  exit 0
fi
gh pr create --base develop --head "$branch" --title "$title" --body "$body"
