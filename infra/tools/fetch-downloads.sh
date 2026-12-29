#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# fetch-downloads.sh <downloads>
#
# Fills <downloads> with every linux/amd64 download CI makes from a release host, each checked
# against its pin: what infra/tools/tools.lock, infra/tools/test-tools.lock and the kind cell's
# kubectl.lock pin, and the envtest archive the heavy-job Dockerfile pins (the same one ci.yml's
# envtest-cache job pins; heavy-job-image.yml fails when they drift apart). Each tool is
# installed into a scratch directory with INSTALL_TOOLS_DOWNLOADS=<downloads>, so <downloads>
# ends up holding the checked files under their hashes.
#
# CI keeps <downloads> in the Actions cache under one key, the hash of those pins: ci.yml's
# tool-downloads job fills and saves it on a push to develop or main, and every other job only
# restores it (#1883). One entry of about 420 MB per pin hash and branch, rather than one per
# job, in a cache whose 10 GB also hold the Go caches.
set -euo pipefail

downloads="${1:?usage: $0 <downloads>}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
dockerfile="$repo/infra/images/heavy-job/Dockerfile"
arg() { sed -n "s/^ARG $1=//p" "$dockerfile"; }
version="$(arg ENVTEST_K8S_VERSION)"
sum="$(arg ENVTEST_ARCHIVE_SHA512)"
[[ -n "$version" && -n "$sum" ]] || { echo "fetch-downloads: $dockerfile pins no envtest version or sha512" >&2; exit 1; }

scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
mkdir -p "$downloads"
export INSTALL_TOOLS_DOWNLOADS="$downloads"
# cosign and oras first: the OCI artifacts of the other locks are installed with them.
grep -P '^(cosign|oras)\t' "$here/tools.lock" >"$scratch/oci.lock"
bash "$here/install-tools.sh" "$scratch/oci.lock" "$scratch/oci-bin" linux/amd64
export PATH="$scratch/oci-bin:$PATH"
bash "$here/install-tools.sh" "$here/tools.lock" "$scratch/tools" linux/amd64
bash "$here/install-tools.sh" "$here/test-tools.lock" "$scratch/test-tools" linux/amd64
bash "$here/install-tools.sh" "$repo/infra/tests/kind/operator-apply/kubectl.lock" "$scratch/kind-tools" linux/amd64
bash "$here/install-envtest.sh" "$version" "$sum" "$scratch/envtest.tar.gz" "$scratch/envtest"
