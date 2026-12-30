#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
# KEDA and its HTTP add-on for install.sh, in the order the cell helmfile's needs give them.
# Source it after parallel.sh, then call install_keda. It uses what install.sh defines: $repo,
# $here and $work, and chart_version, locked_sha, fetch, pinned and phase.
#
# First the two CRD releases, side by side: keda-crds (infra/helm/keda-crds, the keda.sh CRDs,
# checked against what the locked kedacore/keda package renders) and keda-http-addon-crds. Then
# KEDA and the add-on, side by side: the add-on chart creates a keda.sh ScaledObject for its
# interceptor and its operator watches ScaledObjects, which needs the keda.sh CRDs and not KEDA
# itself. KEDA's admission webhook has failurePolicy Ignore, so a ScaledObject created before
# it answers is admitted, as on a cell.
#
# shellcheck disable=SC2154 # $repo, $here and $work are install.sh's.

# The vendored keda.sh CRDs hold what the locked KEDA chart renders.
check_keda_crds() {
  bash "$here/keda-crds-check.sh" "$work/keda.tgz" "$repo/infra/helm/keda/values.yaml" "$repo/infra/helm/keda-crds"
}

install_keda_crds() {
  check_keda_crds
  helm install keda-crds "$repo/infra/helm/keda-crds" --namespace keda --wait --timeout 2m
  phase "keda-crds installed"
}

# The http.keda.sh CRDs from the release the cell helmfile installs them with
# (infra/helm/keda-http-addon-crds).
install_keda_http_addon_crds() {
  helm install keda-http-addon-crds "$repo/infra/helm/keda-http-addon-crds" --namespace keda --wait --timeout 2m
  phase "keda-http-addon-crds installed"
}

# KEDA, the autoscaler of every workload of a cell, with the platform's values, which leave its
# CRDs to keda-crds: the scale tests run its real ScaledObject controller and the HPA it derives.
install_keda_core() {
  helm install keda "$work/keda.tgz" --namespace keda \
    --values "$repo/infra/helm/keda/values.yaml" --set image.pullPolicy=IfNotPresent \
    --set image.keda.tag="$(pinned ghcr.io/kedacore/keda)" \
    --set image.metricsApiServer.tag="$(pinned ghcr.io/kedacore/keda-metrics-apiserver)" \
    --set image.webhooks.tag="$(pinned ghcr.io/kedacore/keda-admission-webhooks)" \
    --wait --timeout 5m
  phase "keda installed"
}

# The add-on chart with the platform's values, so the interceptor tests forward real requests
# through it. The chart takes one tag for its three images, so they are pulled by the tag the
# values set, which must be the one images.lock pins; install.sh's imageID check holds each to
# its pinned digest.
install_keda_http_addon() {
  local v addon_tag component pin
  v=$(chart_version kedacore/keda-add-ons-http)
  fetch keda-add-ons-http.tgz "https://kedacore.github.io/charts/keda-add-ons-http-$v.tgz" "$(locked_sha keda-add-ons-http "$v")"
  addon_tag=$(yq -e '.images.tag' "$repo/infra/helm/keda-http-addon/values.yaml")
  for component in interceptor operator scaler; do
    pin=$(pinned "ghcr.io/kedacore/http-add-on-$component")
    [ "${pin%%@*}" = "$addon_tag" ] || { echo "images.lock pins http-add-on-$component at ${pin%%@*}, the add-on values at $addon_tag" >&2; return 1; }
  done
  helm install keda-http-addon "$work/keda-add-ons-http.tgz" --namespace keda \
    --values "$repo/infra/helm/keda-http-addon/values.yaml" \
    --set images.tag="$addon_tag" \
    --set interceptor.pullPolicy=IfNotPresent --set operator.pullPolicy=IfNotPresent --set scaler.pullPolicy=IfNotPresent \
    --wait --timeout 5m
  phase "keda-http-addon installed"
}

# Runs as one of install.sh's background jobs, so its own jobs start from empty lists: the
# others' processes are not its children.
install_keda() {
  local v
  # shellcheck disable=SC2034 # parallel.sh's lists.
  background_names=() background_pids=()
  v=$(chart_version kedacore/keda)
  fetch keda.tgz "https://kedacore.github.io/charts/keda-$v.tgz" "$(locked_sha keda "$v")"
  kubectl create namespace keda
  background keda-crds install_keda_crds
  background keda-http-addon-crds install_keda_http_addon_crds
  wait_background
  background keda-core install_keda_core
  background keda-http-addon install_keda_http_addon
  wait_background
}
