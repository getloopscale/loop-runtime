#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# failed-spec-rerun.sh <sha>
#
# Diagnosis of a red official round: the journeys of its failed specs run again, alone and once,
# on the same commit and the same platform (dev-loop.sh with no component, the fixture bound), so
# a failure that reproduces is told from a suspected flake minutes after the round, not hours.
# validate-deployed.sh starts it as a unit of its own once a round exits red.
#
# It never changes the round's result: it posts no staging/validate and no staging/validate-full,
# only staging/failed-spec-rerun, and that status is never success.
#   - the journeys failed again: failure, "reproduced";
#   - they passed: error, "suspected flake", and an issue per journey through alarm.sh
#     (suspected-flake-<journey>), since a spec that fails only sometimes is a bug to fix, not a
#     green to keep;
#   - dev-loop.sh did not run them (staging moved to another commit, the rebuild's window, the lock
#     not free in time): error, "not run".
set -euo pipefail

[[ $# -eq 1 && "$1" =~ ^[0-9a-f]{40}$ ]] || { echo "usage: $0 <full sha of the red round's commit>" >&2; exit 2; }
sha="$1" short="${1:0:7}"
deploy_state="${RERUN_DEPLOY_STATE:-/var/lib/loop-runtime-staging/deploy}"
checkout="$deploy_state/checkout"
github_api="${RERUN_GITHUB_API:-https://api.github.com}"
github_repo="${RERUN_GITHUB_REPO:-getloopscale/loop-runtime}"
github_token_cmd="${RERUN_GITHUB_TOKEN_CMD:-/usr/local/lib/loop-runtime-staging/github-token.sh}"
alarm="${RERUN_ALARM:-/usr/local/lib/loop-runtime-staging/alarm.sh}"
log_file="$deploy_state/logs/$sha.validate.log"

work=$(mktemp -d /var/tmp/failed-spec-rerun.XXXXXX 2>/dev/null || mktemp -d)
cleanup() {
  rm -rf "$work"
  # validate-deployed.sh runs a copy of this script under /var/tmp, which goes with the run.
  [[ "${BASH_SOURCE[0]}" != /var/tmp/failed-spec-rerun.*.sh ]] || rm -f "${BASH_SOURCE[0]}"
}
trap cleanup EXIT

say() { printf 'failed-spec-rerun: %s\n' "$*"; }

post() {
  local token body
  token=$(GITHUB_APP_FALLBACK_TOKEN_FILE=/etc/loop-runtime-staging/github-status-token bash "$github_token_cmd") ||
    { say "no GitHub token from $github_token_cmd to post $1"; return 1; }
  body=$(python3 -I -c 'import json, sys; print(json.dumps({"state": sys.argv[1], "description": sys.argv[2][:140], "context": "staging/failed-spec-rerun"}))' "$1" "$2")
  curl -fsS --max-time 30 -H @<(printf 'Authorization: Bearer %s\n' "$token") -H "Accept: application/vnd.github+json" \
    -H "Content-Type: application/json" -X POST "$github_api/repos/$github_repo/statuses/$sha" -d "$body" >/dev/null ||
    { say "could not post staging/failed-spec-rerun $1 on $short"; return 1; }
  say "staging/failed-spec-rerun $1: $2"
}

# The journey of each failed spec, the last label of its "[FAIL]" line, once each in order.
mapfile -t journeys < <(sed -nE 's/^\s*\[FAIL\] .*\[live, dogfood, ([^],]+)\]\s*$/\1/p' "$log_file" 2>/dev/null | awk '!seen[$0]++')
if (( ${#journeys[@]} == 0 )); then
  say "no failed spec in $log_file: nothing to rerun"
  exit 0
fi
filter=$(printf '%s\n' "${journeys[@]}" | paste -sd'|' | sed 's/|/ || /g')

# dev-loop.sh from the commit itself: the deploy checkout moves with the next deploy.
dev_loop="${RERUN_DEV_LOOP:-}"
if [[ -z "$dev_loop" ]]; then
  git clone --quiet --no-checkout --shared "$checkout" "$work/src"
  git -C "$work/src" -c advice.detachedHead=false checkout --quiet "$sha"
  dev_loop="$work/src/infra/staging/dev-loop.sh"
fi

post pending "rerunning $filter alone on $short, as a diagnosis of its red round" || true
code=0
DEV_LOOP_BIND_FIXTURE=yes bash "$dev_loop" "$sha" "$filter" 2>&1 | tee "$work/round.out" || code=$?
ran=$(grep -oE "journey .* exit [0-9]+; log .*" "$work/round.out" | tail -n 1) || ran=""
at=$(date -u +%H:%MZ)
if [[ -z "$ran" ]]; then
  post error "rerun of $filter not run (exit $code): $(tail -n 1 "$work/round.out")" || true
  exit 1
fi
round_log="${ran##*; log }"
if (( code != 0 )); then
  post failure "reproduced: $filter failed again alone at $at; log $round_log on the staging host" || true
  exit 0
fi
post error "suspected flake: $filter passed alone at $at after failing in the round; the round stays red" || true
for journey in "${journeys[@]}"; do
  details="$work/details-$journey"
  {
    echo "The journey $journey failed in the official staging round of $sha and passed when it ran again alone at $at."
    echo "Round log: $log_file"
    echo "Rerun log: $round_log"
    echo
    grep -E "^\s*\[FAIL\] .*\[live, dogfood, $journey\]" "$log_file" || true
  } >"$details"
  bash "$alarm" raise "suspected-flake-$journey" "suspected flake: $journey failed in the round of $short and passed alone" "$details" ||
    say "the issue for the suspected flake of $journey could not be raised"
done
