#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
# Creates the kind cluster the operator kind tests run against: the Kubernetes version of the
# cells, the API server audit log with the policy EKS uses, and the controllers the tests
# need from a cell (cert-manager, External Secrets, Traefik with two replicas, the Argo Rollouts
# controller, which runs AnalysisRuns, KEDA and its HTTP add-on) at the chart versions the cell helmfile installs, with the
# platform's own values. Every chart package is checked against its sha256 before helm reads
# it, and every controller image against the digest images.lock pins.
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

# The audit log directory kind.yaml shares with the runner.
# A log left by an earlier cluster on this host would pass for the new API server's: it goes.
audit_dir=/tmp/loop-runtime-kind-audit
if clusters="$(kind get clusters)" && grep -qxF -- "$cluster" <<<"$clusters"; then
  echo "kind cluster $cluster already exists: delete it first, its audit log is in $audit_dir" >&2
  exit 1
fi
sudo rm -rf "$audit_dir"
mkdir -p "$audit_dir"
# The policy the API server starts with: kind.yaml mounts this directory into the node and passes
# the audit flags to kubeadm, so the first API server already writes the log and none restarts.
policy_dir=/tmp/loop-runtime-kind-audit-policy
sudo rm -rf "$policy_dir"
mkdir -p "$policy_dir"
cp "$here/audit-policy.yaml" "$policy_dir/policy.yaml"
# phase <name>: the seconds since the script started, so a slow step shows in the CI log.
phase() { echo "install.sh: $1 at +${SECONDS}s"; }
# shellcheck source=infra/tests/kind/operator-apply/parallel.sh
. "$here/parallel.sh"
# The node image with every pinned image already in it, when the registry serves the one this
# lock names (node-image.sh, published by kind-node-image.yml); kind.yaml's own otherwise.
node_image=$(bash "$here/node-image.sh" choose)
phase "node image chosen"
kind create cluster --name "$cluster" --config "$here/kind.yaml" --image "$node_image" --wait 120s
phase "cluster created"

# Every controller image the charts below run, pulled into the node by the digest images.lock
# pins, all at once and while the charts below install: one after another, inside each
# `helm install --wait`, the pulls held most of the 4.3 min this script took (run 52490962021,
# Inferido from the waits on each install). An image the node image already holds is not pulled
# again. The charts reference the same tag@digest with IfNotPresent, so the
# kubelet finds them; check-images.sh below still holds every container's imageID to the lock.
prepull_pids=()
prepull_refs=()
while read -r repository _ digest; do
  docker exec "$node" sh -c 'if crictl inspecti -q "$1" >/dev/null 2>&1; then echo present; else crictl pull "$1"; fi' \
    prepull "$repository@$digest" >"$work/prepull.${#prepull_pids[@]}.log" 2>&1 &
  prepull_pids+=("$!")
  prepull_refs+=("$repository@$digest")
done < <(grep -vE '^[[:space:]]*(#|$)' "$images")
prepull() {
  local i failed=0
  for i in "${!prepull_pids[@]}"; do
    if ! wait "${prepull_pids[i]}"; then
      cat "$work/prepull.$i.log" >&2
      echo "${prepull_refs[i]} did not pull into $node" >&2
      failed=1
    fi
  done
  (( failed == 0 )) || exit 1
  local present
  present=$(cat "$work"/prepull.*.log | grep -cx present || true)
  phase "images pulled (${present} of ${#prepull_refs[@]} were in the node image)"
}

# The tests read the in-flight sidecars as the operator does, at the pods' addresses, but they
# run on the runner: route the node's pod range through the node. A route the host already has
# to that range is not replaced: the install stops instead.
node_ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$node")
pod_cidr=$(kubectl get node "$node" -o jsonpath='{.spec.podCIDR}')
[ -n "$node_ip" ] && [ -n "$pod_cidr" ] || { echo "no address or pod range for $node" >&2; exit 1; }
sudo ip route add "$pod_cidr" via "$node_ip"

# Audit log: kind.yaml starts the API server with the policy and the log, so the log exists once
# the API server answers.
for _ in $(seq 1 60); do
  if docker exec "$node" test -s /var/log/kubernetes/audit/audit.log && kubectl get --raw /readyz >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
docker exec "$node" test -s /var/log/kubernetes/audit/audit.log || { echo "the API server writes no audit log" >&2; exit 1; }
docker exec "$node" grep -q -- '--audit-policy-file=/etc/kubernetes/audit/policy.yaml' /etc/kubernetes/manifests/kube-apiserver.yaml ||
  { echo "the API server runs without the audit policy kind.yaml passes" >&2; exit 1; }
# The API server creates its log readable by root only; the tests read it on the runner. With
# --audit-log-maxsize at 4 GiB the log is not rotated during a run, so the mode holds.
docker exec "$node" chmod 0644 /var/log/kubernetes/audit/audit.log
test -r "$audit_dir/audit.log" && grep -q '"auditID"' "$audit_dir/audit.log" || { echo "the runner cannot read the audit log at $audit_dir/audit.log" >&2; exit 1; }
kubectl get --raw /readyz >/dev/null

phase "audit log on"

# The controllers, at once: each chart with its dependencies in order, and the charts that do not
# depend on one another side by side. One after another, their `helm install --wait` took 123 to
# 210 s of the job (run 52529082515). A chart that fails stops the script with its name and log.
install_cert_manager() {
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
  phase "cert-manager installed"
}

# External Secrets, which writes the Secret of each ExternalSecret into the environments'
# namespaces: a controller the barrier fences, like cert-manager. Its three containers run one
# image.
install_external_secrets() {
  eso=$(pinned ghcr.io/external-secrets/external-secrets)
  v=$(chart_version external-secrets/external-secrets)
  fetch external-secrets.tgz \
    "https://github.com/external-secrets/external-secrets/releases/download/helm-chart-$v/external-secrets-$v.tgz" \
    "$(locked_sha external-secrets "$v")"
  helm install external-secrets "$work/external-secrets.tgz" --namespace external-secrets --create-namespace \
    --values "$repo/infra/helm/external-secrets/values.yaml" \
    --set image.repository=ghcr.io/external-secrets/external-secrets --set image.tag="$eso" \
    --set webhook.image.repository=ghcr.io/external-secrets/external-secrets --set webhook.image.tag="$eso" \
    --set certController.image.repository=ghcr.io/external-secrets/external-secrets --set certController.image.tag="$eso" \
    --wait --timeout 5m
  phase "external-secrets installed"
}

# Traefik after its CRDs, which the middlewares below are.
install_traefik() {
  helm install traefik-crds "$repo/infra/helm/traefik-crds" --namespace kube-system --wait --timeout 3m
  phase "traefik-crds installed"
  # The middlewares the cell's routes use, before the router: the websecure entry point puts the
  # rate limit in front of every route (values-cell.yaml), and Traefik disables a route whose
  # middleware does not exist. kind trusts no forwarded peer, so the plain file is the one
  # render-middlewares.sh prints for it.
  kubectl create namespace traefik --dry-run=client -o yaml | kubectl apply -f -
  bash "$repo/infra/helm/traefik/render-middlewares.sh" "$here/no-trusted-peers.yaml" | kubectl apply -f -
  v=$(chart_version traefik/traefik)
  fetch traefik.tgz "https://traefik.github.io/charts/traefik/traefik-$v.tgz" "$(locked_sha traefik "$v")"
  helm install traefik "$work/traefik.tgz" --namespace traefik --create-namespace --skip-crds \
    --values "$repo/infra/helm/traefik/values.yaml" --values "$repo/infra/helm/traefik/values-cell.yaml" \
    --values "$here/traefik-kind.yaml" \
    --set image.registry=mirror.gcr.io --set image.repository=library/traefik \
    --set image.tag="$(pinned mirror.gcr.io/library/traefik)" \
    --wait --timeout 5m
  phase "traefik installed"
}

# The platform's wrapper chart, with the dependency its Chart.lock names. The package digest
# is the one argo-helm's index.yaml publishes for argo-rollouts 2.38.1 (Argo Rollouts 1.7.2).
install_argo_rollouts() {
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
  phase "argo-rollouts installed"
}

# KEDA, the autoscaler of every workload of a cell, with the platform's values: the scale tests
# run its real ScaledObject controller and the HPA it derives.
install_keda() {
  v=$(chart_version kedacore/keda)
  fetch keda.tgz "https://kedacore.github.io/charts/keda-$v.tgz" "$(locked_sha keda "$v")"
  helm install keda "$work/keda.tgz" --namespace keda --create-namespace \
    --values "$repo/infra/helm/keda/values.yaml" --set image.pullPolicy=IfNotPresent \
    --set image.keda.tag="$(pinned ghcr.io/kedacore/keda)" \
    --set image.metricsApiServer.tag="$(pinned ghcr.io/kedacore/keda-metrics-apiserver)" \
    --set image.webhooks.tag="$(pinned ghcr.io/kedacore/keda-admission-webhooks)" \
    --wait --timeout 5m
  phase "keda installed"

  # The KEDA HTTP add-on, which serves the apps that scale to zero: its CRDs from the release the
  # cell helmfile installs them with (infra/helm/keda-http-addon-crds), then the chart with the
  # platform's values, so the interceptor tests forward real requests through it. The chart takes
  # one tag for its three images, so they are pulled by the tag the values set, which must be the
  # one images.lock pins; the imageID check below holds each to its pinned digest.
  helm install keda-http-addon-crds "$repo/infra/helm/keda-http-addon-crds" --namespace keda --wait --timeout 2m
  phase "keda-http-addon-crds installed"
  v=$(chart_version kedacore/keda-add-ons-http)
  fetch keda-add-ons-http.tgz "https://kedacore.github.io/charts/keda-add-ons-http-$v.tgz" "$(locked_sha keda-add-ons-http "$v")"
  addon_tag=$(yq -e '.images.tag' "$repo/infra/helm/keda-http-addon/values.yaml")
  for component in interceptor operator scaler; do
    pin=$(pinned "ghcr.io/kedacore/http-add-on-$component")
    [ "${pin%%@*}" = "$addon_tag" ] || { echo "images.lock pins http-add-on-$component at ${pin%%@*}, the add-on values at $addon_tag" >&2; exit 1; }
  done
  helm install keda-http-addon "$work/keda-add-ons-http.tgz" --namespace keda \
    --values "$repo/infra/helm/keda-http-addon/values.yaml" \
    --set images.tag="$addon_tag" \
    --set interceptor.pullPolicy=IfNotPresent --set operator.pullPolicy=IfNotPresent --set scaler.pullPolicy=IfNotPresent \
    --wait --timeout 5m
  phase "keda-http-addon installed"
  bash "$repo/infra/staging/keda-http-addon-crd-check.sh" "$(kubectl config current-context)"
}

background cert-manager install_cert_manager
background external-secrets install_external_secrets
background traefik install_traefik
background argo-rollouts install_argo_rollouts
background keda install_keda
wait_background
phase "controllers installed"
prepull

# The cell delivery RBAC, rendered by helm from the chart the cell helmfile installs: the
# ClusterRoles and Roles of the operator and the agent. The tests bind each run's operator to the
# operator's roles, so it holds exactly what production grants.
kubectl create namespace loop-runtime-system
helm dependency build "$repo/charts/loop-runtime-admission-policies" >/dev/null
helm template loop-runtime-admission-policies "$repo/charts/loop-runtime-admission-policies" \
  --namespace loop-runtime-system --show-only templates/rbac-cell-delivery.yaml >"$work/rbac-cell-delivery.yaml"
for role in clusterrole/loop-runtime-delivery-operator clusterrole/loop-runtime-delivery-operator-inventory \
  role/loop-runtime-delivery-operator-record role/loop-runtime-delivery-operator-registrations \
  role/loop-runtime-delivery-operator-routers; do
  grep -q "name: ${role#*/}$" "$work/rbac-cell-delivery.yaml" || { echo "the chart renders no $role" >&2; exit 1; }
done
kubectl apply -f "$work/rbac-cell-delivery.yaml"

# The cell's CRDs, from the chart and the values the cell helmfile installs them with: the
# release sequence tests write EnvironmentReleases, and the EnvironmentRegistrations the
# operator reads an environment's namespaces from, and the operator's OwnershipRoots.
helm dependency build "$repo/charts/loop-runtime-crds" >/dev/null
helm template loop-runtime-crds "$repo/charts/loop-runtime-crds" \
  --values "$repo/charts/loop-runtime-crds/values-cell.yaml" >"$work/loop-runtime-crds.yaml"
for crd in environmentreleases environmentregistrations ownershiproots; do
  grep -q "name: $crd.runtime.getloopscale.com$" "$work/loop-runtime-crds.yaml" || { echo "the cell's CRDs hold no $crd" >&2; exit 1; }
done
kubectl apply --server-side -f "$work/loop-runtime-crds.yaml"
kubectl wait --for condition=Established --timeout=60s \
  crd/environmentreleases.runtime.getloopscale.com crd/environmentregistrations.runtime.getloopscale.com \
  crd/ownershiproots.runtime.getloopscale.com

# The in-flight sidecar of the backend pods, pulled by its pinned digest: a pod that prints its
# version, so the check below sees the digest the node pulled.
kubectl create namespace kind-images
kubectl -n kind-images run envoy --restart=Never --image="mirror.gcr.io/envoyproxy/envoy:$(pinned mirror.gcr.io/envoyproxy/envoy)" -- --version
kubectl -n kind-images wait --for=jsonpath='{.status.phase}'=Succeeded pod/envoy --timeout=180s

# The app of the backend pods (operators/internal/kindtest/backend), built from this checkout and
# loaded into the node, never pulled. Its tag is the binary's SHA-256, and the tests read the
# reference from KIND_BACKEND_IMAGE, as the awsemulator tests read the API image they build.
mkdir -p "$work/backend-image"
(cd "$repo/operators" && CGO_ENABLED=0 GOWORK=off go build -trimpath -o "$work/backend-image/backend" ./internal/kindtest/backend)
printf 'FROM scratch\nCOPY backend /backend\nUSER 65532\nENTRYPOINT ["/backend"]\n' >"$work/backend-image/Dockerfile"
backend_image="localhost/loop-runtime-kind-backend:$(sha256sum "$work/backend-image/backend" | cut -c1-16)"
docker build -q -t "$backend_image" "$work/backend-image"
kind load docker-image "$backend_image" --name "$cluster"
echo "KIND_BACKEND_IMAGE=$backend_image"
if [ -n "${GITHUB_ENV:-}" ]; then echo "KIND_BACKEND_IMAGE=$backend_image" >>"$GITHUB_ENV"; fi

# Every controller container, init containers included, runs one of the pinned images, by the
# digest the node pulled, and every pinned image runs. The containers come from each pod's
# spec, so a declared container the status does not report yet is listed with no imageID and
# fails the check instead of going unseen.
for ns in cert-manager external-secrets traefik argo-rollouts keda kind-images; do
  kubectl get pods -n "$ns" -o json | jq -r '
    .items[] | . as $pod
    | ((.status.initContainerStatuses // []) + (.status.containerStatuses // [])) as $statuses
    | ((.spec.initContainers // []) + .spec.containers)[] | .name as $name
    | [$pod.metadata.name + "/" + $name, ([$statuses[] | select(.name == $name) | .imageID][0] // "")]
    | @tsv'
done | bash "$here/check-images.sh" "$images"

# Two Traefik replicas, each ready: the routing tests tell one router from the other.
[ "$(kubectl -n traefik get deploy traefik -o jsonpath='{.status.readyReplicas}')" = 2 ] || {
  echo "Traefik does not run two ready replicas" >&2
  exit 1
}

kubectl get pods -A
