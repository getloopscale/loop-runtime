#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
# Fails when the keda.sh CRDs vendored in infra/helm/keda-crds are not, file for file and byte
# for byte, what a kedacore/keda chart package renders under templates/crds with the platform's
# values: a KEDA upgrade must bring its CRDs along.
#
# Usage: keda-crds-check.sh <kedacore/keda package> <values file> <keda-crds chart directory>
set -euo pipefail

package=${1:?usage: keda-crds-check.sh <package> <values> <chart>}
values=${2:?usage: keda-crds-check.sh <package> <values> <chart>}
chart=${3:?usage: keda-crds-check.sh <package> <values> <chart>}
rendered=$(mktemp -d)
trap 'rm -rf "$rendered"' EXIT

in_package=$(tar -tzf "$package" | sed -n 's#^[^/]*/templates/crds/\([^/]*\.yaml\)$#\1#p' | sort)
[ -n "$in_package" ] || { echo "$package has no templates/crds/*.yaml" >&2; exit 1; }
vendored=$(find "$chart/files" -maxdepth 1 -name '*.yaml' -printf '%f\n' | sort)
if [ "$in_package" != "$vendored" ]; then
  echo "$chart/files does not hold the CRD files of $package:" >&2
  diff <(printf '%s\n' "$in_package") <(printf '%s\n' "$vendored") >&2 || exit 1
  exit 1
fi

failed=0
while read -r name; do
  helm template keda "$package" --namespace keda --values "$values" --set crds.install=true \
    --show-only "templates/crds/$name" >"$rendered/$name"
  if ! cmp -s "$rendered/$name" "$chart/files/$name"; then
    echo "$chart/files/$name is not what $package renders; render it again with:" >&2
    echo "  helm template keda $package --namespace keda --values $values --set crds.install=true --show-only templates/crds/$name > $chart/files/$name" >&2
    failed=1
  fi
done <<<"$in_package"
exit "$failed"
