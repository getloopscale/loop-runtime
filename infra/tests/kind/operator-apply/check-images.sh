#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# check-images.sh <images.lock>
#
# Reads "<pod>/<container><TAB><imageID>" for every container a controller pod declares, init
# containers included, on stdin, and fails unless each one carries a digest images.lock pins and each
# pinned digest runs in some container. A container without an imageID fails too: what it
# ran cannot be checked. The imageID is what the node pulled, so a tag moved under the chart
# cannot pass.
set -euo pipefail

images="${1:?usage: $0 <images.lock> < name-TAB-imageID lines}"
listed=$(cat)
[ -n "$listed" ] || { echo "no controller container is listed" >&2; exit 1; }
running=""
while IFS=$'\t' read -r name id; do
  [ -n "$name" ] || continue
  [ -n "$id" ] || { echo "container $name reports no imageID" >&2; exit 1; }
  running+="$id"$'\n'
done <<<"$listed"
running=${running%$'\n'}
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
