#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# tools.sh <tools dir> <root> <envtest version> <envtest sha512>
#
# Installs the heavy-job image's pinned tools under <root>, from the locks and installers in
# <tools dir> (a copy of infra/tools): helm, kubectl, helmfile, jq and yq in <root>/opt/tools,
# test-tools.lock in <root>/opt/test-tools, and the envtest binaries in
# <root>/opt/envtest/k8s/<version>-linux-amd64. cosign and oras, which install the source
# builds, stay in a scratch directory.
#
# The Dockerfile runs it with <root> /, and fetch-downloads.sh runs it on a CI runner with a
# scratch <root> to fill INSTALL_TOOLS_DOWNLOADS: one list of what the image downloads.
set -euo pipefail

usage="usage: $0 <tools dir> <root> <envtest version> <envtest sha512>"
tools="${1:?$usage}"
root="${2:?$usage}"
version="${3:?$usage}"
sum="${4:?$usage}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
grep -P '^(cosign|oras)\t' "$tools/tools.lock" >"$work/oci.lock"
bash "$tools/install-tools.sh" "$work/oci.lock" "$work/oci-bin" linux/amd64
export PATH="$work/oci-bin:$PATH"
grep -P '^(helm|kubectl|helmfile|jq|yq)\t' "$tools/tools.lock" >"$work/job.lock"
bash "$tools/install-tools.sh" "$work/job.lock" "$root/opt/tools" linux/amd64
bash "$tools/install-tools.sh" "$tools/test-tools.lock" "$root/opt/test-tools" linux/amd64
assets="$root/opt/envtest/k8s/${version}-linux-amd64"
bash "$tools/install-envtest.sh" "$version" "$sum" "$work/envtest.tar.gz" "$assets"
for binary in kube-apiserver etcd kubectl; do
  test -x "$assets/$binary"
done
