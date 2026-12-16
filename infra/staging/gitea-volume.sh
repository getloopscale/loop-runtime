#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# What staging's core cluster needs before the core sync puts Gitea on an EBS volume.
#
#   gitea-volume.sh snapshot-controller <context>
#       installs the VolumeSnapshot kinds and their controller, unless that version runs.
#       Staging only: on EKS they are an add-on (infra-live compute/eks-core).
#   gitea-volume.sh claim-class <context>
#       prints the StorageClass of Gitea's claim, or nothing when there is no claim. A
#       claim's class cannot change, so a deploy passes it on as
#       LOOP_RUNTIME_GITEA_CLAIM_CLASS and the next rebuild makes the claim with the
#       class of the environment.
set -euo pipefail

VERSION=v8.7.1
SOURCE="https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/$VERSION"
retry="$(dirname "${BASH_SOURCE[0]}")/retry.sh"

[[ $# -eq 2 ]] || { echo "usage: gitea-volume.sh snapshot-controller|claim-class <context>" >&2; exit 2; }
context=$2

case "$1" in
  snapshot-controller)
    image=$(kubectl --context "$context" -n kube-system get deployment snapshot-controller --ignore-not-found \
      -o jsonpath='{.spec.template.spec.containers[0].image}')
    [[ "$image" != *":$VERSION" ]] || exit 0
    for kind in volumesnapshotclasses volumesnapshotcontents volumesnapshots; do
      bash "$retry" kubectl --context "$context" apply --server-side \
        -f "$SOURCE/client/config/crd/snapshot.storage.k8s.io_$kind.yaml"
    done
    bash "$retry" kubectl --context "$context" apply \
      -f "$SOURCE/deploy/kubernetes/snapshot-controller/rbac-snapshot-controller.yaml" \
      -f "$SOURCE/deploy/kubernetes/snapshot-controller/setup-snapshot-controller.yaml"
    ;;
  claim-class)
    kubectl --context "$context" -n loop-runtime-system get pvc gitea-shared-storage --ignore-not-found \
      -o jsonpath='{.spec.storageClassName}'
    ;;
  *) echo "gitea-volume.sh: unknown verb $1" >&2; exit 2 ;;
esac
