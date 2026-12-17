#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# velero-drain.sh: lets the Velero backups of the core cluster finish before `staging:down`
# stops the emulator whose S3 they are written to.
#
# The nightly rebuild starts at 06:00 UTC, the minute the 6-hourly schedules of
# infra/helm/velero/values-schedules.yaml fire. The teardown stopped the emulator under
# them: every night the 06:00 backups were lost, and on 2026-12-17 three of them were
# counted as failed and LoopRuntimeVeleroBackupFailing fired for six hours (#707).
#
# Every schedule is paused first, so none starts a backup during the wait; the cluster is
# deleted right after, and a rebuild installs the schedules again unpaused. Then the drain
# waits until no backup is New, has no phase yet, or is still running, on two listings in a
# row: the schedule controller may have read a schedule just before the pause and create
# its backup a moment later.
#
# It never fails the teardown:
#   - a core cluster that does not answer (the emulator is already empty after a crash or a
#     reboot) has nothing to drain;
#   - a backup still running at VELERO_DRAIN_TIMEOUT_SECONDS (default 600) is named and cut,
#     because waiting longer would hold the nightly rebuild, and the failure alert reports
#     the cut backup. From 2026-12-10 to 2026-12-17 the scheduled backups took 1 to 8
#     seconds on average (velero_backup_duration_seconds).
set -euo pipefail

# The staging kubeconfig, whose contexts get their token from the emulator's EKS, as the
# restore drill reaches the clusters.
KUBECONFIG_FILE="${VELERO_DRAIN_KUBECONFIG:-/var/lib/loop-runtime-staging/kubeconfig}"
EMULATOR_DIR="${VELERO_DRAIN_EMULATOR_DIR:-/var/lib/aws-emulator/.aws/emulator/9597}"
CONTEXT="${VELERO_DRAIN_CONTEXT:-core}"
NAMESPACE="${VELERO_DRAIN_NAMESPACE:-velero-system}"
TIMEOUT_SECONDS="${VELERO_DRAIN_TIMEOUT_SECONDS:-600}"
POLL_SECONDS="${VELERO_DRAIN_POLL_SECONDS:-5}"
[[ "$TIMEOUT_SECONDS" =~ ^[0-9]+$ ]] || { echo "velero-drain: VELERO_DRAIN_TIMEOUT_SECONDS is not a number of seconds: $TIMEOUT_SECONDS" >&2; exit 2; }
[[ "$POLL_SECONDS" =~ ^[1-9][0-9]*$ ]] || { echo "velero-drain: VELERO_DRAIN_POLL_SECONDS is not a positive number of seconds: $POLL_SECONDS" >&2; exit 2; }

export KUBECONFIG="$KUBECONFIG_FILE" AWS_CONFIG_FILE="$EMULATOR_DIR/config" \
  AWS_SHARED_CREDENTIALS_FILE="$EMULATOR_DIR/emulator_credentials" AWS_CA_BUNDLE="$EMULATOR_DIR/ca.pem" \
  AWS_ENDPOINT_URL=https://localhost:9597 AWS_REGION=us-east-1

log() { printf 'velero-drain: %s\n' "$*" >&2; }
kube() { kubectl --context "$CONTEXT" -n "$NAMESPACE" --request-timeout=20s "$@"; }
# kubectl's stderr, kept apart from the names and phases it prints.
errors=$(mktemp)
trap 'rm -f "$errors"' EXIT
last_error() { tail -n 1 "$errors"; }

if ! schedules=$(kube get schedules.velero.io -o name 2>"$errors"); then
  log "$CONTEXT does not answer, nothing to drain: $(last_error)"
  exit 0
fi

for schedule in $schedules; do
  if ! kube patch schedules.velero.io "${schedule#*/}" --type merge -p '{"spec":{"paused":true}}' >/dev/null 2>"$errors"; then
    log "could not pause ${schedule#*/}, it may start a backup during the wait: $(last_error)"
  fi
done
log "paused $(wc -w <<<"$schedules") schedules on $CONTEXT"

deadline=$(( $(date +%s) + TIMEOUT_SECONDS ))
clean=0
while :; do
  # The backups whose phase is not final. A backup Velero has not picked up has the phase
  # New, or none. A listing that fails says nothing either way: the next poll asks again.
  if ! listing=$(kube get backups.velero.io -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.phase}{"\n"}{end}' 2>"$errors"); then
    left="(the backups could not be listed: $(last_error))"
  else
    left=$(awk 'NF && $2 !~ /^(Completed|PartiallyFailed|Failed|FailedValidation|Deleting)$/ { print $1 }' <<<"$listing" | tr '\n' ' ')
    left="${left% }"
  fi
  if [[ -z "$left" ]]; then
    clean=$((clean + 1))
    if (( clean >= 2 )); then
      log "no backup in flight on $CONTEXT"
      exit 0
    fi
    sleep "$POLL_SECONDS"
    continue
  fi
  clean=0
  if (( $(date +%s) >= deadline )); then
    log "still running after ${TIMEOUT_SECONDS}s, cut by the teardown: $left"
    exit 0
  fi
  log "waiting for $left"
  sleep "$POLL_SECONDS"
done
