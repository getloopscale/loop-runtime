#!/bin/sh
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Rotates OpenBao's audit file, which OpenBao itself never does. It runs as a sidecar of
# the server (infra/helmfile/secrets.helmfile.yaml.gotmpl) in a shared process namespace:
# once the file passes AUDIT_MAX_BYTES it is renamed and the server gets SIGHUP, on which
# it reopens the path. Lines written between the two land in the renamed file, so none is
# lost. AUDIT_FILES_KEPT renamed files are kept, the oldest deleted first.
#
# A failed step is logged and tried again on the next pass: this container ending would
# restart nothing useful, and the server keeps serving through its stdout device.
set -u

: "${AUDIT_FILE:?the audit file}"
: "${AUDIT_MAX_BYTES:?size at which the file is rotated}"
: "${AUDIT_FILES_KEPT:?how many rotated files stay}"
INTERVAL="${AUDIT_ROTATE_INTERVAL_SECONDS:-60}"

rotate() {
  i=$AUDIT_FILES_KEPT
  while [ "$i" -gt 1 ]; do
    previous=$((i - 1))
    if [ -e "$AUDIT_FILE.$previous" ]; then
      mv -f "$AUDIT_FILE.$previous" "$AUDIT_FILE.$i" || return 1
    fi
    i=$previous
  done
  mv -f "$AUDIT_FILE" "$AUDIT_FILE.1" || return 1
  pid=$(pidof bao) || { echo "audit-rotate: no bao process to signal" >&2; return 1; }
  # shellcheck disable=SC2086 # pidof may print more than one pid
  kill -HUP $pid
}

trap 'exit 0' TERM INT
while :; do
  size=$(stat -c %s "$AUDIT_FILE" 2>/dev/null || echo 0)
  if [ "$size" -ge "$AUDIT_MAX_BYTES" ]; then
    if rotate; then
      echo "audit-rotate: rotated $AUDIT_FILE at $size bytes"
    else
      echo "audit-rotate: rotating $AUDIT_FILE failed at $size bytes" >&2
    fi
  fi
  sleep "$INTERVAL" &
  wait $!
done
