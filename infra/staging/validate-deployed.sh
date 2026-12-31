#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# validate-deployed.sh: validates the commit the last successful deploy handed over.
# loop-runtime-staging-validate.service runs it, under the platform lock the deploy and the
# rebuild take; infra/staging/deploy.sh writes the commit to $STATE_DIR/validate-next and
# starts the unit, and nothing else does (#1123).
#
# The handed commit is taken before the validation starts, so a failed validation is not run
# again: the next deploy hands over the next commit. A checkout that is no longer at the handed
# commit (a rebuild took the lock first) is not validated, since the round would test another
# deployment than the one handed over.
set -euo pipefail

STATE_DIR="${DEPLOY_STATE_DIR:-/var/lib/loop-runtime-staging/deploy}"
CHECKOUT="$STATE_DIR/checkout"
NEXT="$STATE_DIR/validate-next"

log() { printf '%s staging-validate-deployed: %s\n' "$(date -u +%FT%TZ)" "$*" >&2; }
fail() { log "error: $*"; exit 1; }

if [[ ! -s "$NEXT" ]]; then
  log "no deployed commit waits for its validation"
  exit 0
fi
sha=$(tr -d '[:space:]' <"$NEXT")
rm -f "$NEXT"
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || fail "$NEXT held '$sha', which is no commit"
head=$(git -C "$CHECKOUT" rev-parse HEAD) || fail "no checkout at $CHECKOUT"
[[ "$head" == "$sha" ]] || fail "the checkout is at ${head:0:7}, not at the deployed $sha: $sha is not validated"

# The validation of a deployed commit, given its SHA. Empty: the checkout's validate.sh.
VALIDATE_CMD="${DEPLOY_VALIDATE_RUN_CMD:-bash $CHECKOUT/infra/staging/validate.sh}"
log "validating ${sha:0:7}"
code=0
$VALIDATE_CMD "$sha" || code=$?
# A red round (exit 1; a round stopped from outside exits 143) has the journeys of its failed specs
# run again alone, as a diagnosis that never changes its result (failed-spec-rerun.sh). The rerun
# runs as a unit of its own, from a copy of the script, so it outlives this unit and its lock.
if (( code == 1 )); then
  if [[ -n "${DEPLOY_RERUN_CMD:-}" ]]; then
    $DEPLOY_RERUN_CMD "$sha" || log "error: the rerun of the failed specs of ${sha:0:7} could not be started"
  elif [[ -f "$CHECKOUT/infra/staging/failed-spec-rerun.sh" ]]; then
    rerun=$(mktemp /var/tmp/failed-spec-rerun.XXXXXX.sh)
    cp "$CHECKOUT/infra/staging/failed-spec-rerun.sh" "$rerun"
    systemd-run --no-block --collect --unit "loop-runtime-staging-rerun-${sha:0:7}" \
      --setenv=HOME=/root --setenv=PATH="$PATH" bash "$rerun" "$sha" ||
      log "error: the rerun of the failed specs of ${sha:0:7} could not be started"
  fi
fi
(( code == 0 )) || fail "${sha:0:7}: the validation exited $code; see $STATE_DIR/logs/$sha.validate.log"
log "${sha:0:7} validated"
