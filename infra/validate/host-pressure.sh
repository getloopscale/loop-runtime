#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# host-pressure.sh <pressure-dir> <max-memory-%> <max-io-%>: says whether the host has room
# for the screen pass. It reads the kernel's pressure stall information (PSI) in
# <pressure-dir> (/proc/pressure on the host), the share of the last five minutes (avg300 of
# the "some" line) in which at least one task waited for memory or for IO. It prints both
# and exits 0 when each is below its maximum, 1 when either is not, and 2 when a file cannot
# be read, so a host without PSI fails plainly instead of passing.
#
# Why pressure and not the load average: on staging the load swings from 2 to 17 with half
# the CPU idle, and every 5xx the screen pass met came with memory and IO stalls (#1113).
set -euo pipefail

if (( $# != 3 )); then
  echo "usage: host-pressure.sh <pressure-dir> <max-memory-%> <max-io-%>" >&2
  exit 2
fi
dir=$1 max_memory=$2 max_io=$3
# A maximum like "5%" or "5,0" would be compared as text and admit any pressure; one above
# 100 admits every host and 0 none.
for max in "$max_memory" "$max_io"; do
  if [[ ! "$max" =~ ^[0-9]+(\.[0-9]+)?$ ]] || ! awk -v m="$max" 'BEGIN { exit !(m > 0 && m <= 100) }'; then
    echo "the pressure maximum '$max' is not a percent above 0 and up to 100" >&2
    exit 2
  fi
done

# The avg300 of the "some" line of a PSI file: "some avg10=0.00 avg60=0.00 avg300=1.23 total=5".
avg300() {
  local file="$dir/$1" value
  if ! value=$(awk '$1 == "some" { for (i = 2; i <= NF; i++) if ($i ~ /^avg300=/) { sub(/^avg300=/, "", $i); print $i } }' "$file" 2>/dev/null) ||
    [[ ! "$value" =~ ^[0-9]+(\.[0-9]+)?$ ]]; then
    echo "$file has no avg300 on its some line; the host's pressure cannot be read" >&2
    return 2
  fi
  echo "$value"
}

memory=$(avg300 memory) || exit 2
io=$(avg300 io) || exit 2
echo "memory pressure $memory% and IO pressure $io% over five minutes (the screen pass needs below $max_memory% and $max_io%)"
awk -v m="$memory" -v mm="$max_memory" -v i="$io" -v mi="$max_io" 'BEGIN { exit !(m < mm && i < mi) }'
