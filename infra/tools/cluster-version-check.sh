#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# cluster-version-check.sh <context>...
#
# Fails unless every named kubectl context reports a server on KUBERNETES_MINOR of
# infra/kubernetes/version.conf, the minor the kind cell, envtest and the kubectl of
# infra/tools/tools.lock are held to. The clusters come from getloopscale/infra-live, which
# sets their EKS version (eks_kubernetes_version, _envcommon/compute-eks.hcl): the staging
# deploy and the preprod preflight run this check, and it is where the two repositories meet.
set -euo pipefail

usage="usage: cluster-version-check.sh <context>..."
[ $# -gt 0 ] || { echo "cluster-version-check: error: name at least one context; $usage" >&2; exit 2; }
source_file="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/kubernetes/version.conf"
# shellcheck source=SCRIPTDIR/../kubernetes/version.conf
. "$source_file"
want="${KUBERNETES_MINOR:?cluster-version-check: error: $source_file sets no KUBERNETES_MINOR}"

failed=0
behind=0
for ctx in "$@"; do
  if ! json=$(kubectl --context "$ctx" version -o json 2>&1); then
    echo "cluster-version-check: error: cluster $ctx did not report its version: $json" >&2
    failed=1
    continue
  fi
  if ! got=$(printf '%s' "$json" | jq -er '.serverVersion | "\(.major).\(.minor | sub("[^0-9]"; ""; "g"))"' 2>/dev/null); then
    echo "cluster-version-check: error: cluster $ctx reported a version the check cannot read: $json" >&2
    failed=1
  elif [ "$got" != "$want" ]; then
    echo "cluster-version-check: error: cluster $ctx runs Kubernetes $got; infra/kubernetes/version.conf sets $want" >&2
    behind=$((behind + 1))
    failed=1
  fi
done
if [ "$behind" -gt 0 ]; then
  # A cluster keeps the version it was created with, so right after version.conf moves to a new
  # minor this fails on purpose until the environment is rebuilt (staging) or upgraded.
  echo "cluster-version-check: error: $behind of $# clusters are not on Kubernetes $want. The EKS version infra-live gives the environment (eks_kubernetes_version, _envcommon/compute-eks.hcl) and infra/kubernetes/version.conf must name the same minor. Right after either changes, this fails until the clusters are rebuilt or upgraded to $want." >&2
fi
exit "$failed"
