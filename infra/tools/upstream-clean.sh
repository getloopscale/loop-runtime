#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# upstream-clean.sh <source-builds.lock>
#
# For each tool the pipeline builds from source, scans the linux/amd64 binary of its upstream's
# latest release with trivy (CRITICAL and HIGH, fixed only, the heavy-job image's gate). It prints
# one line per release with none: "<name> <tag>: <url>". Those tools can go back to the upstream
# binary. A download or a scan that fails ends it with an error, never as "clean". Needs curl, jq,
# sha256sum, tar and trivy.
set -euo pipefail

lock="${1:?usage: $0 <source-builds.lock>}"
die() { printf 'upstream-clean: %s\n' "$*" >&2; exit 1; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fetch() { curl -fsSL --retry 3 -o "$2" "$1" || die "cannot download $1"; }

while IFS= read -r line || [[ -n "$line" ]]; do
  [[ -z "${line//[[:space:]]/}" || "$line" == \#* ]] && continue
  IFS=$'\t' read -r name _ repo _ <<<"$line"
  tag=$(curl -fsSL --retry 3 -H 'Accept: application/vnd.github+json' ${GITHUB_TOKEN:+-H "Authorization: Bearer $GITHUB_TOKEN"} \
    "https://api.github.com/repos/$repo/releases/latest" | jq -r .tag_name) || die "cannot read the latest release of $repo"
  [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "$repo's latest release is '$tag', not vX.Y.Z"
  v=${tag#v} base="https://github.com/$repo/releases/download/$tag"
  case "$name" in
    promtool) asset="prometheus-$v.linux-amd64.tar.gz" sums=sha256sums.txt member="prometheus-$v.linux-amd64/promtool" ;;
    task) asset=task_linux_amd64.tar.gz sums=task_checksums.txt member=task ;;
    helmfile) asset="helmfile_${v}_linux_amd64.tar.gz" sums="helmfile_${v}_checksums.txt" member=helmfile ;;
    *) die "no upstream asset known for $name; add it here" ;;
  esac
  dir="$work/$name"
  mkdir -p "$dir/scan"
  fetch "$base/$asset" "$dir/$asset"
  fetch "$base/$sums" "$dir/sums"
  want=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1 }' "$dir/sums")
  [[ "$want" =~ ^[0-9a-f]{64}$ ]] || die "$sums of $repo $tag has no sha256 for $asset"
  echo "$want  $dir/$asset" | sha256sum -c --quiet - || die "$asset of $repo $tag does not match $sums"
  tar -xzf "$dir/$asset" -C "$dir" "$member" || die "$asset of $repo $tag has no $member"
  cp "$dir/$member" "$dir/scan/$name"
  rc=0
  trivy rootfs --quiet --scanners vuln --severity CRITICAL,HIGH --ignore-unfixed --exit-code 3 "$dir/scan" >"$dir/trivy.txt" 2>&1 || rc=$?
  case $rc in
    0) printf '%s %s: %s\n' "$name" "$tag" "$base/$asset" ;;
    3) printf 'upstream-clean: %s %s still has CRITICAL or HIGH vulnerabilities with a fix\n' "$name" "$tag" >&2 ;;
    *) cat "$dir/trivy.txt" >&2; die "trivy failed on $name $tag (exit $rc)" ;;
  esac
done <"$lock"
