#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# check-images.sh <images.lock>
#
# Reads the imageID of every controller container on stdin, one per line, and fails unless
# each one carries a digest images.lock pins and each pinned digest runs in some container.
# The imageID is what the node pulled, so a tag moved under the chart cannot pass.
set -euo pipefail

images="${1:?usage: $0 <images.lock> < imageIDs}"
running=$(sed '/^[[:space:]]*$/d')
[ -n "$running" ] || { echo "no controller container reports an imageID" >&2; exit 1; }

pinned=$(awk '$1 !~ /^#/ && NF == 3 { print $3 }' "$images")
[ -n "$pinned" ] || { echo "$images pins no image" >&2; exit 1; }

while read -r id; do
  digest=${id##*@}
  grep -qxF "$digest" <<<"$pinned" || { echo "container image $id is not pinned in $images" >&2; exit 1; }
done <<<"$running"

while read -r repository _ digest; do
  case "$repository" in '#'* | '') continue ;; esac
  grep -qF "@$digest" <<<"$running" || { echo "pinned image $repository@$digest runs in no container" >&2; exit 1; }
done <"$images"

echo "every controller container runs a pinned image:"
sort -u <<<"$running"
