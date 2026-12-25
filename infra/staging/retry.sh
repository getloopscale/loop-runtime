#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# retry.sh <command> [args...]: runs the command, and again after a pause when it fails with
# a transient error, up to RETRY_ATTEMPTS times. A helmfile sync adds every chart repository it
# names, and one repository that did not answer once failed whole rebuilds (#288). A sync is
# idempotent, so running it again is safe.
#
# Only a failure whose stderr shows a transient cause runs again: a timeout, a connection or
# DNS failure, HTTP 429 or 5xx, a webhook or API server not answering yet, or a kind whose CRD
# another release is still installing. Any other failure (a schema violation, an invalid
# manifest, a chart missing from the mirror) ends at once with its exit code: running it twice
# more only made the error take three times as long to surface (#659). The patterns are the
# failures staging's syncs recovered from on a second run, in the deploy and rebuild logs.
# stdout passes through untouched.
set -uo pipefail

attempts="${RETRY_ATTEMPTS:-3}"
pause="${RETRY_PAUSE_SECONDS:-30}"
[[ $# -gt 0 ]] || { echo "usage: retry.sh <command> [args...]" >&2; exit 2; }

transient='context deadline exceeded|timed out|[Tt]imeout|connection refused|connection reset|broken pipe|unexpected EOF|no such host|[Tt]emporary failure in name resolution|cannot be reached|[Tt]oo [Mm]any [Rr]equests|\b429\b|\b5[0-9][0-9] [A-Z]|status code:? 5[0-9][0-9]|[Ss]ervice [Uu]navailable|[Bb]ad [Gg]ateway|failed calling webhook|no endpoints available|the server is currently unable to handle the request|etcdserver: (request timed out|leader changed)|resource mapping not found|no matches for kind|ensure CRDs are installed first'

stderr_log="$(mktemp)"
trap 'rm -f "$stderr_log"' EXIT

for (( attempt = 1; ; attempt++ )); do
  # stderr goes through tee, synchronously, so it is complete when the command has ended.
  { "$@" 2>&1 1>&3 3>&- | tee "$stderr_log" >&2; } 3>&1
  status=${PIPESTATUS[0]}
  (( status == 0 )) && exit 0
  if ! grep -qE "$transient" "$stderr_log"; then
    echo "retry.sh: $1 failed with exit $status, and its error is not transient: not running it again" >&2
    exit "$status"
  fi
  if (( attempt >= attempts )); then
    echo "retry.sh: $1 failed $attempt times, the last with exit $status" >&2
    exit "$status"
  fi
  echo "retry.sh: $1 failed with exit $status (attempt $attempt of $attempts), with a transient error; again in ${pause}s" >&2
  sleep "$pause"
done
