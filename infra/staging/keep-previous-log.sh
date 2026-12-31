#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# keep-previous-log.sh <log file>
#
# Moves a round's log aside, as <name>.<UTC time it was last written>.log, before the next round
# of the same commit writes its own: the deploy and the validation of a commit run again after
# the nightly rebuild, and each truncated the log of the round before it. A missing or empty log
# is left as it is. The move keeps the file's mode.
set -euo pipefail

(( $# == 1 )) || { echo "usage: $0 <log file>" >&2; exit 2; }
file="$1"
[[ -s "$file" ]] || exit 0
stem="${file%.log}"
kept="$stem.$(date -u -r "$file" +%Y%m%dT%H%M%SZ)"
target="$kept.log"
n=1
while [[ -e "$target" ]]; do
  n=$((n + 1))
  target="$kept-$n.log"
done
mv -- "$file" "$target"
