#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# images.sh
#
# Checks that the images preprod runs (platformImages of infra/helmfile/environments/preprod.yaml)
# are in GHCR, where their publish workflows push them under the first seven characters of the
# commit. Only the public ones: it reads GHCR as anyone can, and names the private ones it did not
# check.
#
# The private ones are checked, and all of them are copied to the ECR the clusters pull from, by
# getloopscale/infra-live's preprod-images.yml. Never let this repository read those packages: it
# is public, and the token of a fork's pull request would read them too.
#
# Needs oras (.github/workflows/preprod-images.yml).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
environment="${PREPROD_ENVIRONMENT_FILE:-infra/helmfile/environments/preprod.yaml}"
# A package that is missing and one that is private answer alike, so the private ones are listed.
private=" loopconsole loopconsole-dashboard looprag loopguardrails loopprompt loopstore loopdatabases "

log() { printf 'preprod-images: %s\n' "$*" >&2; }

# <image> <GHCR tag>, one per line. loop-sandbox names its tags sha-, and publishes the files its
# microVMs boot from as a second image of the same commit.
pins="$(python3 - "$environment" <<'PY'
import sys, yaml
for image, commit in yaml.safe_load(open(sys.argv[1]))["platformImages"]["tags"].items():
    names = [image, "loopsandbox-firecracker"] if image == "loopsandbox" else [image]
    prefix = "sha" if image == "loopsandbox" else "develop"
    for name in names:
        print(name, f"{prefix}-{commit[:7]}")
PY
)"
[[ -n "$pins" ]] || { log "$environment pins no image"; exit 1; }

found=0 missing=0 unchecked=()
while read -r image tag; do
  if failure="$(oras resolve "ghcr.io/getloopscale/$image:$tag" 2>&1 >/dev/null)"; then
    found=$((found + 1))
  elif [[ "$private" == *" $image "* ]]; then
    unchecked+=("$image:$tag")
  else
    log "cannot read ghcr.io/getloopscale/$image:$tag: $failure"
    missing=$((missing + 1))
  fi
done <<<"$pins"

if (( ${#unchecked[@]} > 0 )); then
  {
    echo "### ${#unchecked[@]} private images were not checked"
    echo
    # shellcheck disable=SC2016 # Markdown, not a command
    printf -- '- `%s`\n' "${unchecked[@]}"
    echo
    echo "This repository cannot read them. Dispatch preprod-images.yml of getloopscale/infra-live, action check, with the commit of this change."
  } >> "${GITHUB_STEP_SUMMARY:-/dev/stderr}"
  echo "::warning title=Private images not checked::${#unchecked[@]} private images were not checked: ${unchecked[*]}. Check them with preprod-images.yml of getloopscale/infra-live"
fi
(( missing == 0 )) || { log "$missing pinned images cannot be read"; exit 1; }
log "$found public images are in GHCR"
