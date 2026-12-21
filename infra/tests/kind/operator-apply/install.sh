#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
# Creates the kind cluster the operator apply tests run against: the Kubernetes version of the
# cells, the API server audit log, and the controllers a cell runs (cert-manager, Traefik,
# External Secrets, KEDA, Argo Rollouts) at the chart versions the cell helmfile installs,
# with the platform's own values. Every chart package is checked against its sha256 before
# helm reads it.
#
# Usage: install.sh <cluster name>
set -euo pipefail

cluster=${1:?usage: install.sh <cluster name>}
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../../../.." && pwd)
helmfile=$repo/infra/helmfile/cell.helmfile.yaml.gotmpl
lock=$repo/infra/helmfile/environments/preprod.charts.lock
work=$(mktemp -d)
node="$cluster-control-plane"

# The version the cell helmfile pins on the line after `chart: <ref>`.
chart_version() {
  local v
  v=$(awk -v want="chart: $1" 'index($0, want) { getline; sub(/.*version: /, ""); sub(/\{\{.*/, ""); print; exit }' "$helmfile")
  [ -n "$v" ] || { echo "no version for $1 in $helmfile" >&2; exit 1; }
  printf '%s' "$v"
}

# The sha256 preprod.charts.lock records for a chart package.
locked_sha() {
  local s
  s=$(awk -v n="$1" -v v="$2" '$1 == n && $2 == v { print $3; exit }' "$lock")
  [ -n "$s" ] || { echo "no sha256 for $1 $2 in $lock" >&2; exit 1; }
  printf '%s' "$s"
}

images=$here/images.lock

# pinned <repository>: the tag@digest images.lock pins for it.
pinned() {
  local p
  p=$(awk -v r="$1" '$1 == r { print $2 "@" $3; exit }' "$images")
  [ -n "$p" ] || { echo "no pinned image for $1 in $images" >&2; exit 1; }
  printf '%s' "$p"
}

# fetch <file> <url> <sha256>
fetch() {
  curl -sSfL --retry 3 -o "$work/$1" "$2"
  echo "$3  $work/$1" | sha256sum --check --quiet
}

kind create cluster --name "$cluster" --config "$here/kind.yaml" --wait 120s

# Audit log. kubeadm's API differs between versions, so the flags go into the static pod
# manifest directly; the kubelet restarts the API server with them.
docker exec "$node" mkdir -p /etc/kubernetes/audit /var/log/kubernetes/audit
docker cp "$here/audit-policy.yaml" "$node:/etc/kubernetes/audit/policy.yaml"
manifest=/etc/kubernetes/manifests/kube-apiserver.yaml
docker exec "$node" cp "$manifest" /tmp/kube-apiserver.yaml
docker exec "$node" sed -i \
  -e 's#^    - kube-apiserver$#    - kube-apiserver\n    - --audit-policy-file=/etc/kubernetes/audit/policy.yaml\n    - --audit-log-path=/var/log/kubernetes/audit/audit.log#' \
  -e 's#^    volumeMounts:$#    volumeMounts:\n    - mountPath: /etc/kubernetes/audit\n      name: audit-policy\n      readOnly: true\n    - mountPath: /var/log/kubernetes/audit\n      name: audit-log#' \
  -e 's#^  volumes:$#  volumes:\n  - hostPath:\n      path: /etc/kubernetes/audit\n      type: Directory\n    name: audit-policy\n  - hostPath:\n      path: /var/log/kubernetes/audit\n      type: DirectoryOrCreate\n    name: audit-log#' \
  /tmp/kube-apiserver.yaml
for flag in audit-policy-file audit-log-path; do
  docker exec "$node" grep -q -- "--$flag=" /tmp/kube-apiserver.yaml || { echo "the audit flag $flag did not go in" >&2; exit 1; }
done
docker exec "$node" cp /tmp/kube-apiserver.yaml "$manifest"
# The kubelet notices the manifest, stops the old API server and starts the new one.
for _ in $(seq 1 120); do
  if docker exec "$node" test -s /var/log/kubernetes/audit/audit.log && kubectl get --raw /readyz >/dev/null 2>&1; then
    break
  fi
  sleep 2
done
docker exec "$node" test -s /var/log/kubernetes/audit/audit.log || { echo "the API server writes no audit log" >&2; exit 1; }
kubectl get --raw /readyz >/dev/null

cm_controller=$(pinned quay.io/jetstack/cert-manager-controller)
cm_webhook=$(pinned quay.io/jetstack/cert-manager-webhook)
cm_cainjector=$(pinned quay.io/jetstack/cert-manager-cainjector)
v=$(chart_version jetstack/cert-manager)
fetch cert-manager.tgz "https://charts.jetstack.io/charts/cert-manager-$v.tgz" "$(locked_sha cert-manager "$v")"
helm install cert-manager "$work/cert-manager.tgz" --namespace cert-manager --create-namespace \
  --values "$repo/infra/helm/cert-manager/values.yaml" --set crds.enabled=true \
  --set startupapicheck.enabled=false \
  --set image.digest="${cm_controller#*@}" --set webhook.image.digest="${cm_webhook#*@}" \
  --set cainjector.image.digest="${cm_cainjector#*@}" \
  --wait --timeout 5m

helm install traefik-crds "$repo/infra/helm/traefik-crds" --namespace kube-system --wait --timeout 3m
v=$(chart_version traefik/traefik)
fetch traefik.tgz "https://traefik.github.io/charts/traefik/traefik-$v.tgz" "$(locked_sha traefik "$v")"
helm install traefik "$work/traefik.tgz" --namespace traefik --create-namespace --skip-crds \
  --values "$repo/infra/helm/traefik/values.yaml" --values "$here/traefik-kind.yaml" \
  --set image.registry=mirror.gcr.io --set image.repository=library/traefik \
  --set image.tag="$(pinned mirror.gcr.io/library/traefik)" \
  --wait --timeout 5m

v=$(chart_version external-secrets/external-secrets)
fetch external-secrets.tgz \
  "https://github.com/external-secrets/external-secrets/releases/download/helm-chart-$v/external-secrets-$v.tgz" \
  "$(locked_sha external-secrets "$v")"
helm install external-secrets "$work/external-secrets.tgz" --namespace external-secrets --create-namespace \
  --values "$repo/infra/helm/external-secrets/values.yaml" \
  --set image.repository=oci.external-secrets.io/external-secrets/external-secrets \
  --set image.tag="$(pinned oci.external-secrets.io/external-secrets/external-secrets)" \
  --set webhook.image.repository=oci.external-secrets.io/external-secrets/external-secrets \
  --set webhook.image.tag="$(pinned oci.external-secrets.io/external-secrets/external-secrets)" \
  --set certController.image.repository=oci.external-secrets.io/external-secrets/external-secrets \
  --set certController.image.tag="$(pinned oci.external-secrets.io/external-secrets/external-secrets)" \
  --wait --timeout 5m

v=$(chart_version kedacore/keda)
fetch keda.tgz "https://kedacore.github.io/charts/keda-$v.tgz" "$(locked_sha keda "$v")"
helm install keda "$work/keda.tgz" --namespace keda --create-namespace \
  --values "$repo/infra/helm/keda/values.yaml" \
  --set image.keda.tag="$(pinned ghcr.io/kedacore/keda)" \
  --set image.metricsApiServer.tag="$(pinned ghcr.io/kedacore/keda-metrics-apiserver)" \
  --set image.webhooks.tag="$(pinned ghcr.io/kedacore/keda-admission-webhooks)" \
  --wait --timeout 5m

# The HTTPScaledObject kind of keda-add-ons-http 0.8.0, which the type matrix lists: the
# absence check walks every kind of the matrix and reads a kind the cluster does not serve as
# indeterminate. Only its CRD is installed; no test creates one.
fetch httpscaledobjects.yaml \
  "https://raw.githubusercontent.com/kedacore/http-add-on/v0.8.0/config/crd/bases/http.keda.sh_httpscaledobjects.yaml" \
  f310bd57b1fd4199ed11ea34c5add0dbdf29c7f504777b4535554a7fd635fd94
kubectl apply --server-side -f "$work/httpscaledobjects.yaml"
kubectl wait --for condition=established --timeout=60s crd/httpscaledobjects.http.keda.sh

# The platform's wrapper chart, with the dependency its Chart.lock names. The package digest
# is the one argo-helm's index.yaml publishes for argo-rollouts 2.38.1 (Argo Rollouts 1.7.2).
rollouts_version=$(yq -e '.dependencies[] | select(.name == "argo-rollouts") | .version' "$repo/infra/helm/argo-rollouts/Chart.lock")
[ "$rollouts_version" = 2.38.1 ] || { echo "argo-rollouts moved to $rollouts_version; pin its package digest here" >&2; exit 1; }
cp -r "$repo/infra/helm/argo-rollouts" "$work/argo-rollouts-wrapper"
mkdir -p "$work/argo-rollouts-wrapper/charts"
fetch argo-rollouts-wrapper/charts/argo-rollouts-2.38.1.tgz \
  "https://github.com/argoproj/argo-helm/releases/download/argo-rollouts-2.38.1/argo-rollouts-2.38.1.tgz" \
  29404055123b587a6c75369c04c95f04f12fa287a822659a7a1121d456bdab5b
helm install argo-rollouts "$work/argo-rollouts-wrapper" --namespace argo-rollouts --create-namespace \
  --values "$repo/infra/helm/argo-rollouts/values.yaml" \
  --set argo-rollouts.controller.image.tag="$(pinned quay.io/argoproj/argo-rollouts)" \
  --wait --timeout 5m

# Every controller container runs one of the pinned images, by the digest the node pulled, and
# every pinned image runs.
for ns in cert-manager traefik external-secrets keda argo-rollouts; do
  kubectl get pods -n "$ns" -o jsonpath='{range .items[*].status.containerStatuses[*]}{.imageID}{"\n"}{end}'
done | bash "$here/check-images.sh" "$images"

kubectl get pods -A
