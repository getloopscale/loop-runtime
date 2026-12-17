#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# cluster-version-check.sh <major.minor> <context>...
#
# Fails unless every named kubectl context reports a server on <major.minor>. The staging
# deploy passes STAGING_KUBERNETES_VERSION from taskfiles/staging.yml: staging:host:tools keeps
# its own kubectl instead of the lock's while the clusters run a minor the lock's kubectl does
# not support (#658), and this check keeps that declared version true.
set -euo pipefail

want="${1:?usage: cluster-version-check.sh <major.minor> <context>...}"
shift
[ $# -gt 0 ] || { echo "cluster-version-check: error: name at least one context" >&2; exit 2; }

failed=0
for ctx in "$@"; do
  if ! json=$(kubectl --context "$ctx" version -o json 2>&1); then
    echo "cluster-version-check: error: cluster $ctx did not report its version: $json" >&2
    failed=1
    continue
  fi
  got=$(printf '%s' "$json" | jq -r '.serverVersion // empty | "\(.major).\(.minor | sub("[^0-9]"; ""; "g"))"' 2>/dev/null || true)
  if [ -z "$got" ]; then
    echo "cluster-version-check: error: cluster $ctx reported no server version" >&2
    failed=1
  elif [ "$got" != "$want" ]; then
    echo "cluster-version-check: error: cluster $ctx runs Kubernetes $got, but taskfiles/staging.yml sets STAGING_KUBERNETES_VERSION to $want; update it (and drop the kubectl exception of staging:host:tools from 1.36 on, #658)" >&2
    failed=1
  fi
done
exit "$failed"
