#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# The nightly rebuild of staging, run by loop-runtime-staging-rebuild.timer: everything is
# torn down and built again from the head of develop (`task staging:up`), so staging
# never drifts from what the code describes.
#
# The engine images keep the pins the last deploy ran (infra/staging/deploy.sh). After
# the rebuild the deploy timer is made to handle the head of develop again, which
# deploys it and reports its statuses on the new environment. A failed rebuild raises
# the "rebuild" alarm (infra/staging/alarm.sh); a good one clears it.
#
# A good rebuild is followed by the restore drill of the platform's PostgreSQL
# (infra/staging/restore-drill.sh of the rebuilt checkout), which reports its own status
# and alarm. A failed drill fails this run, after everything above has been done.
#
#   rebuild.sh           rebuilds
#   rebuild.sh stopped   the unit's ExecStopPost: raises the alarm when systemd killed the
#                        rebuild, or could not start it, and the rebuild reported nothing
set -euo pipefail

REMOTE="${DEPLOY_REMOTE:-https://github.com/getloopscale/loop-runtime.git}"
BRANCH="${DEPLOY_BRANCH:-develop}"
STATE_DIR="${DEPLOY_STATE_DIR:-/var/lib/loop-runtime-staging/deploy}"
UP_CMD="${REBUILD_UP_CMD:-task staging:up}"
ALARM="${REBUILD_ALARM_CMD:-/usr/local/lib/loop-runtime-staging/alarm.sh}"
# The restore drill, given the rebuilt commit. Empty: the checkout's restore-drill.sh.
RESTORE_DRILL_CMD="${REBUILD_RESTORE_DRILL_CMD:-}"

# Seconds after which a rebuild that still runs raises the alarm. It is not stopped. The
# rebuilds of 2026-12-12 to 2026-12-14 took 26 to 28 minutes.
LATE_AFTER="${REBUILD_LATE_AFTER:-2700}"
# Exists while a failure of this run has been reported.
REPORTED="$STATE_DIR/rebuild-reported"

TOKEN_FILE="${DEPLOY_STATUS_TOKEN_FILE:-/etc/loop-runtime-staging/github-status-token}"
GITHUB_TOKEN_CMD="$(dirname "${BASH_SOURCE[0]}")/github-token.sh"

CHECKOUT="$STATE_DIR/checkout"
LOGS="$STATE_DIR/logs"
mkdir -p "$LOGS"
log() { printf '%s staging-rebuild: %s\n' "$(date -u +%FT%TZ)" "$*" >&2; }

if [[ "${1:-}" == stopped ]]; then
  if [[ "${SERVICE_RESULT:-success}" != success && ! -e "$REPORTED" ]]; then
    $ALARM raise rebuild "The nightly rebuild stopped before it ended: systemd reports $SERVICE_RESULT."
  fi
  rm -f "$REPORTED"
  exit 0
fi
rm -f "$REPORTED"

# git_remote <git arguments>: git with the token of the staging GitHub App as its credential for $REMOTE, which a
# private repository asks for. git runs github-token.sh itself, so the token is never in a
# process list, a log or the checkout's configuration. A public repository asks for nothing.
git_remote() {
  local credential=()
  if [[ "$REMOTE" =~ ^https?://[^/]+ && -f "$GITHUB_TOKEN_CMD" ]]; then
    credential=(-c "credential.${BASH_REMATCH[0]}.helper=" -c "credential.${BASH_REMATCH[0]}.helper=!bash '$GITHUB_TOKEN_CMD' credential")
  fi
  GIT_TERMINAL_PROMPT=0 GITHUB_APP_API="${GITHUB_APP_API:-https://api.github.com}" GITHUB_APP_FALLBACK_TOKEN_FILE="$TOKEN_FILE" git "${credential[@]}" "$@"
}

if [[ ! -d "$CHECKOUT/.git" ]]; then
  git_remote clone --quiet "$REMOTE" "$CHECKOUT"
fi
git_remote -C "$CHECKOUT" fetch --quiet origin "$BRANCH"
git -C "$CHECKOUT" switch --quiet --detach FETCH_HEAD
sha=$(git -C "$CHECKOUT" rev-parse HEAD)

values=""
if [[ -f "$STATE_DIR/state-values.json" ]]; then
  values="$STATE_DIR/state-values.json"
fi
rebuild_log="$LOGS/rebuild-$(date -u +%Y%m%dT%H%M%SZ).log"
log "rebuilding staging at ${sha:0:7} (log: $rebuild_log)"
(sleep "$LATE_AFTER" && $ALARM raise rebuild "The nightly rebuild at ${sha:0:7} is still running after $((LATE_AFTER / 60)) minutes." "$rebuild_log") &
late=$!
stop_late() { pkill -P "$late" || true; kill "$late" 2>/dev/null || true; }
trap stop_late EXIT
if (cd "$CHECKOUT" && STAGING_STATE_VALUES="$values" $UP_CMD) >"$rebuild_log" 2>&1; then
  stop_late
  rm -f "$STATE_DIR/handled"
  $ALARM clear rebuild "the nightly rebuild at ${sha:0:7} succeeded."
  log "rebuilt at ${sha:0:7}"
else
  code=$?
  stop_late
  touch "$REPORTED"
  $ALARM raise rebuild "The nightly rebuild at ${sha:0:7} failed: \`$UP_CMD\` exited $code." "$rebuild_log"
  log "error: the rebuild at ${sha:0:7} exited $code; see $rebuild_log"
  exit "$code"
fi

if [[ -z "$RESTORE_DRILL_CMD" ]]; then
  if [[ ! -f "$CHECKOUT/infra/staging/restore-drill.sh" ]]; then
    log "${sha:0:7} has no infra/staging/restore-drill.sh; no restore drill"
    exit 0
  fi
  RESTORE_DRILL_CMD="bash $CHECKOUT/infra/staging/restore-drill.sh"
fi
# The drill raises its own alarm.
$RESTORE_DRILL_CMD "$sha" || { code=$?; touch "$REPORTED"; exit "$code"; }
