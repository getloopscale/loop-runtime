#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
# Creates the kind cluster the run network tests run against (operators/internal/runnetkind):
# kind.yaml's node with Calico as the CNI, from the release manifest checked against its
# sha256, with every image pinned by digest. It loads the backend image the tests probe with
# and prints KIND_BACKEND_IMAGE.
#
# Usage: install.sh <cluster name>
set -euo pipefail

cluster=${1:?usage: install.sh <cluster name>}
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../../../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

calico_version=v3.33.1
calico_manifest_sha256=3368e62807b949438842e31f46c9b6df741731b4c755d0a622dd062b2cb20495
# The multi-arch index digests of the manifest's three images at that version (quay.io).
declare -A calico_digests=(
  [calico]=sha256:fc7c26a079896ada2bea3b0bd7732430e0b095a9af726ed2150fe0894d748d4b
  [node]=sha256:1820b229f4aa6192bd2fc73930fcebd724387e6b8ff944c45061e81529bbd337
  [third-party-cni-plugins]=sha256:3e1f07559df83c36cc3ff6db7d288e8893893ea9517434d5d9cf1e326737b6f3
)

if kind get clusters | grep -qx "$cluster"; then
  echo "kind cluster $cluster already exists: delete it first" >&2
  exit 1
fi
kind create cluster --name "$cluster" --config "$here/kind.yaml" --wait 0s

curl -sSfL --retry 3 -o "$work/calico.yaml" \
  "https://raw.githubusercontent.com/projectcalico/calico/$calico_version/manifests/calico.yaml"
echo "$calico_manifest_sha256  $work/calico.yaml" | sha256sum --check --quiet
for name in "${!calico_digests[@]}"; do
  ref="quay.io/calico/$name:$calico_version"
  grep -q "image: $ref\$" "$work/calico.yaml" || { echo "the manifest runs no $ref" >&2; exit 1; }
  sed -i "s#image: $ref\$#image: $ref@${calico_digests[$name]}#" "$work/calico.yaml"
done
if grep -E 'image: ' "$work/calico.yaml" | grep -vq '@sha256:'; then
  echo "an image of the Calico manifest is not pinned by digest:" >&2
  grep -E 'image: ' "$work/calico.yaml" | grep -v '@sha256:' >&2
  exit 1
fi
kubectl apply --server-side -f "$work/calico.yaml" >/dev/null
kubectl -n kube-system rollout status daemonset/calico-node --timeout=300s
kubectl -n kube-system rollout status deployment/calico-kube-controllers --timeout=300s
kubectl wait --for=condition=Ready node --all --timeout=120s
kubectl -n kube-system rollout status deployment/coredns --timeout=180s

# The probe and server of the tests (operators/internal/kindtest/backend), built from this
# checkout and loaded into the node, never pulled.
mkdir -p "$work/backend-image"
(cd "$repo/operators" && CGO_ENABLED=0 GOWORK=off go build -trimpath -o "$work/backend-image/backend" ./internal/kindtest/backend)
printf 'FROM scratch\nCOPY backend /backend\nUSER 65532\nENTRYPOINT ["/backend"]\n' >"$work/backend-image/Dockerfile"
backend_image="localhost/loop-runtime-kind-backend:$(sha256sum "$work/backend-image/backend" | cut -c1-16)"
docker build -q -t "$backend_image" "$work/backend-image"
kind load docker-image "$backend_image" --name "$cluster"
echo "KIND_BACKEND_IMAGE=$backend_image"
if [ -n "${GITHUB_ENV:-}" ]; then echo "KIND_BACKEND_IMAGE=$backend_image" >>"$GITHUB_ENV"; fi
