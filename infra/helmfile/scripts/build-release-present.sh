#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# build-release-present.sh <build context>
#
# Prints "yes" when the build cluster has a build release (its argo namespace exists) and
# "no" when it has none yet. Only the API's NotFound for that namespace counts as none: any
# other failure to read the cluster, another NotFound included, fails, so a cluster that
# could not be read is never taken for an empty one.
set -euo pipefail

context=${1:?usage: build-release-present.sh <build context>}

if out=$(kubectl --context "$context" get namespace argo -o name 2>&1); then
  echo yes
  exit 0
fi
if [[ "$out" == *'namespaces "argo" not found'* ]]; then
  echo no
  exit 0
fi
printf 'build-release-present: cannot read the build cluster %s: %s\n' "$context" "$out" >&2
exit 1
