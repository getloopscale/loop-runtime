#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# check-ci-parity.sh: run inside the heavy-job image, as heavy-run runs a job (root, the job's tree
# at /work). It fails when a tool CI's test jobs have is missing here, or when git refuses the
# job's tree. heavy-job-image.yml runs it on every build of the image.
set -euo pipefail
missing=()
for tool in go gcc git curl jq yq node python3 unzip xz docker helm kubectl helmfile task trufflehog promtool; do
  command -v "$tool" >/dev/null || missing+=("$tool")
done
[ "${#missing[@]}" = 0 ] || { echo "check-ci-parity: not in the image: ${missing[*]}" >&2; exit 1; }
python3 -c 'import yaml' || { echo "check-ci-parity: python3 has no yaml module (PyYAML)" >&2; exit 1; }
# yq must be mikefarah's v4, which the scripts call, not the Python wrapper of the same name.
yq_version=$(yq --version) && [[ $yq_version == *mikefarah* ]] ||
  { echo "check-ci-parity: yq is not mikefarah/yq: ${yq_version:-}" >&2; exit 1; }

# A tree owned by another user at /work, read with a HOME of its own, as a test that changes HOME
# does: git must still accept it.
[ "$(id -u)" = 0 ] || { echo "check-ci-parity: runs as root, as heavy-run's jobs do" >&2; exit 1; }
[ ! -e /work ] || { echo "check-ci-parity: /work already exists; run it in a fresh container" >&2; exit 1; }
mkdir /work
git -C /work init -q
git -C /work -c user.name=check -c user.email=check@example.invalid commit -q --allow-empty -m check
chown -R 4242:4242 /work
home=$(mktemp -d)
HOME=$home git -C /work rev-parse HEAD >/dev/null ||
  { echo "check-ci-parity: git refuses /work owned by another user once HOME changes" >&2; exit 1; }
echo "check-ci-parity: the image has CI's test tools, and git accepts /work"
