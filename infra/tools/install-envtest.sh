#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# install-envtest.sh <kubernetes version> <sha512> <archive> <destination>
#
# Installs etcd, kube-apiserver and kubectl, the envtest binaries of one Kubernetes version,
# into <destination> from the linux/amd64 release archive of controller-tools. The archive is
# read from <archive> when it is there (ci.yml's operator-admission job restores it from the
# Actions cache) and downloaded to it otherwise, in one attempt: a failed download is an error
# that names the URL, never a retry. Either way it is checked against <sha512>, the hash the
# controller-tools envtest index publishes for it, before anything is unpacked, and an archive
# with another hash is removed. No envtest index is read. Needs bash, curl, sha512sum and tar.
#
# ENVTEST_DOWNLOAD=never makes a missing archive an error instead of a download: the shards of
# ci.yml restore the archive ci.yml's envtest-cache job saved, and never download it.
# ENVTEST_RELEASES_URL replaces the release host, for the tests.
#
# INSTALL_TOOLS_DOWNLOADS, when set, is the directory install-tools.sh keeps its checked
# downloads in: an archive absent from <archive> is taken from there (under its sha512) before
# the release host is asked, and an archive that passed its check is kept there. A kept archive
# is checked like a download. The heavy-job image build reads that directory from the Actions
# cache (infra/tools/fetch-downloads.sh), so an outage of the release host cannot
# fail it (#1883).
set -euo pipefail

usage="usage: $0 <kubernetes version> <sha512> <archive> <destination>"
version="${1:?$usage}"
sum="${2:?$usage}"
archive="${3:?$usage}"
dest="${4:?$usage}"
die() { printf 'install-envtest: %s\n' "$*" >&2; exit 1; }

[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "version $version is not MAJOR.MINOR.PATCH"
[[ "$sum" =~ ^[0-9a-f]{128}$ ]] || die "sha512 $sum is not 128 hex digits"
releases="${ENVTEST_RELEASES_URL:-https://github.com/kubernetes-sigs/controller-tools/releases/download}"
name="envtest-v${version}-linux-amd64.tar.gz"
url="${releases}/envtest-v${version}/${name}"

kept="${INSTALL_TOOLS_DOWNLOADS:+$INSTALL_TOOLS_DOWNLOADS/$sum}"
from="$archive"
if [[ -f "$archive" ]]; then
  printf 'install-envtest: using %s\n' "$archive" >&2
elif [[ -n "$kept" && -f "$kept" ]]; then
  mkdir -p "$(dirname "$archive")"
  cp "$kept" "$archive"
  from="the kept archive $kept"
  printf 'install-envtest: using %s\n' "$from" >&2
elif [[ "${ENVTEST_DOWNLOAD:-}" == never ]]; then
  die "no archive at $archive, and ENVTEST_DOWNLOAD=never: restore the one the envtest-cache job of ci.yml saved"
else
  mkdir -p "$(dirname "$archive")"
  part="${archive}.part"
  status="$(curl -sS -L --connect-timeout 10 --max-time 300 -o "$part" -w '%{http_code}' "$url")" || {
    rm -f "$part"
    die "cannot download $url: curl failed (status ${status:-none})"
  }
  if [[ "$status" != 200 ]]; then
    rm -f "$part"
    die "cannot download $url: HTTP $status"
  fi
  mv "$part" "$archive"
fi

got="$(sha512sum "$archive" | cut -d' ' -f1)"
if [[ "$got" != "$sum" ]]; then
  rm -f "$archive"
  die "sha512 of $from is $got, want $sum; the archive was removed"
fi
if [[ -n "$kept" && ! -f "$kept" ]]; then
  mkdir -p "$INSTALL_TOOLS_DOWNLOADS"
  cp "$archive" "$kept.partial.$$"
  mv "$kept.partial.$$" "$kept"
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
tar -xzf "$archive" -C "$work"
for binary in etcd kube-apiserver kubectl; do
  [[ -f "$work/controller-tools/envtest/$binary" ]] || die "$name has no controller-tools/envtest/$binary"
done
mkdir -p "$dest"
for binary in etcd kube-apiserver kubectl; do
  install -m 0755 "$work/controller-tools/envtest/$binary" "$dest/$binary"
done
printf 'install-envtest: envtest %s in %s\n' "$version" "$dest" >&2
