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
# (infra/staging/restore-drill.sh of the rebuilt checkout), then by the nightly journeys, the
# ones too heavy for every deploy (infra/staging/validate.sh with VALIDATE_NIGHTLY). Each
# reports its own status and alarm, and the journeys run whatever the drill did. A failure of
# either fails this run, after everything above has been done.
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
# The nightly journeys, given the rebuilt commit, run with VALIDATE_NIGHTLY=1. Empty: the
# checkout's validate.sh.
NIGHTLY_CMD="${REBUILD_NIGHTLY_CMD:-}"

# Seconds after which a rebuild that still runs raises the alarm. It is not stopped. The
# rebuilds of 2026-12-12 to 2026-12-14 took 26 to 28 minutes.
LATE_AFTER="${REBUILD_LATE_AFTER:-2700}"
# Exists while a failure of this run has been reported.
REPORTED="$STATE_DIR/rebuild-reported"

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

if [[ ! -d "$CHECKOUT/.git" ]]; then
  git clone --quiet "$REMOTE" "$CHECKOUT"
fi
git -C "$CHECKOUT" fetch --quiet origin "$BRANCH"
git -C "$CHECKOUT" switch --quiet --detach FETCH_HEAD
sha=$(git -C "$CHECKOUT" rev-parse HEAD)

values=""
if [[ -f "$STATE_DIR/state-values.json" ]]; then
  values="$STATE_DIR/state-values.json"
fi
rebuild_log="$LOGS/rebuild-$(date -u +%Y%m%dT%H%M%SZ).log"
# Created private before anything writes to it: systemd runs this with umask 022,
# and the log holds the output of the whole bring-up (#633).
install -m 600 /dev/null "$rebuild_log"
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

# Each raises its own alarm; the first failure's exit code is this run's.
code=0
if [[ -z "$RESTORE_DRILL_CMD" && -f "$CHECKOUT/infra/staging/restore-drill.sh" ]]; then
  RESTORE_DRILL_CMD="bash $CHECKOUT/infra/staging/restore-drill.sh"
fi
if [[ -n "$RESTORE_DRILL_CMD" ]]; then
  $RESTORE_DRILL_CMD "$sha" || code=$?
else
  log "${sha:0:7} has no infra/staging/restore-drill.sh; no restore drill"
fi
if [[ -z "$NIGHTLY_CMD" && -f "$CHECKOUT/infra/staging/validate.sh" ]]; then
  NIGHTLY_CMD="bash $CHECKOUT/infra/staging/validate.sh"
fi
if [[ -n "$NIGHTLY_CMD" ]]; then
  nightly=0
  VALIDATE_NIGHTLY=1 $NIGHTLY_CMD "$sha" || nightly=$?
  (( code != 0 )) || code=$nightly
else
  log "${sha:0:7} has no infra/staging/validate.sh; no nightly journeys"
fi
if (( code != 0 )); then
  touch "$REPORTED"
  exit "$code"
fi
