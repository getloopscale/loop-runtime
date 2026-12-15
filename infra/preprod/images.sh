#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# images.sh <check|copy>
#
# The platform images preprod runs: platformImages of infra/helmfile/environments/preprod.yaml.
# Their publish workflows push them to GHCR, under the first seven characters of the commit.
# The clusters pull them from ECR, under the whole commit.
#
#   check   every pinned image is in GHCR. Names all that are not.
#   copy    check, then copy to ECR what it lacks, by digest and with the signatures and
#           attestations the image has. A second run has nothing to do.
#
# Needs oras, logged in to both registries (.github/workflows/preprod-images.yml).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

usage="usage: $0 <check|copy>"
mode="${1:?$usage}"
[[ "$mode" == check || "$mode" == copy ]] || { echo "$usage" >&2; exit 2; }
environment="${PREPROD_ENVIRONMENT_FILE:-infra/helmfile/environments/preprod.yaml}"

log() { printf 'preprod-images: %s\n' "$*" >&2; }

# <image> <commit> <GHCR tag>, one per line. loop-sandbox names its tags sha-, and publishes
# the files its microVMs boot from as a second image of the same commit.
pins="$(python3 - "$environment" <<'PY'
import sys, yaml
images = yaml.safe_load(open(sys.argv[1]))["platformImages"]
print(images["registry"].rstrip("/"))
for image, commit in images["tags"].items():
    names = [image, "loopsandbox-firecracker"] if image == "loopsandbox" else [image]
    prefix = "sha" if image == "loopsandbox" else "develop"
    for name in names:
        print(name, commit, f"{prefix}-{commit[:7]}")
PY
)"
{ read -r registry; mapfile -t images; } <<<"$pins"

missing=0
declare -A digests
for pin in "${images[@]}"; do
  read -r image commit tag <<<"$pin"
  source="ghcr.io/getloopscale/$image:$tag"
  if ! digests[$image]="$(oras resolve "$source")"; then
    log "cannot read $source. A private package is read only by the repositories its settings list"
    missing=$((missing + 1))
  fi
done
(( missing == 0 )) || { log "$missing of ${#images[@]} pinned images cannot be read; nothing was copied"; exit 1; }
log "all ${#images[@]} pinned images are in GHCR"
[[ "$mode" == copy ]] || exit 0

for pin in "${images[@]}"; do
  read -r image commit tag <<<"$pin"
  target="$registry/$image:$commit"
  digest="${digests[$image]}"
  present="$(oras resolve "$target" 2>/dev/null || true)"
  if [[ "$present" == "$digest" ]]; then
    log "$image is there"
    continue
  fi
  [[ -z "$present" ]] || { log "$target holds $present and GHCR has $digest for that commit"; exit 1; }
  # A signature is either a referrer of the image, which -r copies, or a tag named after its
  # digest. Those go first: the image is what a later run takes as done.
  for kind in sig att; do
    attached="$image:${digest/:/-}.$kind"
    if oras resolve "ghcr.io/getloopscale/$attached" >/dev/null 2>&1 && ! oras resolve "$registry/$attached" >/dev/null 2>&1; then
      oras cp -r "ghcr.io/getloopscale/$attached" "$registry/$attached"
    fi
  done
  oras cp -r "ghcr.io/getloopscale/$image@$digest" "$target"
  [[ "$(oras resolve "$target")" == "$digest" ]] || { log "$target does not hold $digest after the copy"; exit 1; }
  log "copied $image"
done
