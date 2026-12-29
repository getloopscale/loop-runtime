#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# The ServiceMonitor, PodMonitor and PrometheusRule CRDs every cluster's charts create
# objects of, from the same manifests infra:install:monitoring-crds applies.
#
#   monitoring-crds.sh fetch DIR          downloads the three manifests into DIR
#   monitoring-crds.sh apply DIR CTX...   applies them to each cluster, with the monitoring
#                                         namespace and the control-plane node label below
#
# They are two commands so that `task staging:platform` can hand the downloaded manifests to
# infra/staging/on-change.sh as inputs: the apply runs only when the manifests, this script or
# a cluster changed. It took about 15 s on five clusters in every deploy.
set -euo pipefail

CRD_BASE="${MONITORING_CRDS_BASE:-https://raw.githubusercontent.com/prometheus-operator/prometheus-operator/main/example/prometheus-operator-crd}"
CRDS=(monitoring.coreos.com_servicemonitors.yaml monitoring.coreos.com_prometheusrules.yaml monitoring.coreos.com_podmonitors.yaml)

usage="usage: monitoring-crds.sh fetch DIR | apply DIR CONTEXT..."
(( $# >= 2 )) || { echo "$usage" >&2; exit 2; }
command="$1" dir="$2"
shift 2

case "$command" in
  fetch)
    (( $# == 0 )) || { echo "$usage" >&2; exit 2; }
    mkdir -p "$dir"
    for crd in "${CRDS[@]}"; do
      curl -fsSL --retry 3 -o "$dir/$crd" "$CRD_BASE/$crd"
    done
    ;;
  apply)
    (( $# >= 1 )) || { echo "$usage" >&2; exit 2; }
    for crd in "${CRDS[@]}"; do
      [[ -s "$dir/$crd" ]] || { echo "monitoring-crds: $dir/$crd is missing or empty: run fetch first" >&2; exit 1; }
    done
    for ctx in "$@"; do
      kubectl --context "$ctx" create namespace monitoring --dry-run=client -o yaml | kubectl --context "$ctx" apply -f - >/dev/null
      kubectl --context "$ctx" apply --server-side \
        -f "$dir/${CRDS[0]}" -f "$dir/${CRDS[1]}" -f "$dir/${CRDS[2]}"
      # Staging only: the emulator's EKS cluster is a kind cluster, whose control-plane
      # node is a Kubernetes node (an EKS control plane is not) and is no EC2 instance
      # (its providerID is kind://). The AWS Load Balancer Controller registers every
      # node as an instance target unless the node carries this label, and fails the
      # whole target group on that one ("providerID kind://... is invalid for EC2
      # instances"). On EKS no node matches the selector.
      kubectl --context "$ctx" label nodes -l node-role.kubernetes.io/control-plane \
        node.kubernetes.io/exclude-from-external-load-balancers=true --overwrite >/dev/null
    done
    ;;
  *) echo "$usage" >&2; exit 2 ;;
esac
