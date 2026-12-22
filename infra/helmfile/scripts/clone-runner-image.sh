#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# clone-runner-image.sh <environment file> [state values file]
#
# Prints the clone runner image the build helmfile selects: the registry of the environment
# and the tag of the state values file (the pins a staging deploy layers over the
# environment) or else of the environment.
set -euo pipefail

env_file=${1:?usage: clone-runner-image.sh <environment file> [state values file]}
state_values=${2:-}

registry=$(yq -r '.platformImages.registry // ""' "$env_file")
tag=$(yq -r '.platformImages.tags["loopruntime-clone-runner"] // ""' "$env_file")
if [[ -n "$state_values" ]]; then
  pinned=$(yq -r '.platformImages.tags["loopruntime-clone-runner"] // ""' "$state_values")
  [[ -z "$pinned" ]] || tag=$pinned
fi
if [[ -z "$registry" || -z "$tag" ]]; then
  printf 'clone-runner-image: %s pins no loopruntime-clone-runner image\n' "$env_file" >&2
  exit 1
fi
printf '%sloopruntime-clone-runner:%s\n' "$registry" "$tag"
