#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# retry.sh <command> [args...]: runs the command, and again after a pause when it fails,
# up to RETRY_ATTEMPTS times. A helmfile sync adds every chart repository it names, and
# one repository that does not answer once failed whole rebuilds (#288). A sync is
# idempotent, so running it again is safe.
set -uo pipefail

attempts="${RETRY_ATTEMPTS:-3}"
pause="${RETRY_PAUSE_SECONDS:-30}"
[[ $# -gt 0 ]] || { echo "usage: retry.sh <command> [args...]" >&2; exit 2; }

for (( attempt = 1; ; attempt++ )); do
  "$@"
  status=$?
  (( status == 0 )) && exit 0
  if (( attempt >= attempts )); then
    echo "retry.sh: $1 failed $attempt times, the last with exit $status" >&2
    exit "$status"
  fi
  echo "retry.sh: $1 failed with exit $status (attempt $attempt of $attempts); again in ${pause}s" >&2
  sleep "$pause"
done
