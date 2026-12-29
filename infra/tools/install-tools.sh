#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# install-tools.sh <tools.lock> <destination> [linux/amd64|linux/arm64]
#
# Installs every tool infra/tools/tools.lock pins for one platform (by default this machine's)
# into <destination>: the staging host, the preprod runner's machine image and the install all
# take their tools from that file, so their versions cannot drift apart (#647). Every download
# is checked against its sha256 before any tool is installed; a lock line that is not pinned
# (no hash, no HTTPS, `latest`) is refused. Needs bash, curl, sha256sum and tar, and unzip
# for the AWS CLI.
#
# <destination>/tools.lock.sha256 records the sha256 of the lock it installed. A destination
# that already holds that lock's tools is left alone, without a download: the staging deploy
# runs this on every commit. The same mark tells the preprod install that its machine image was
# built from this lock.
#
# INSTALL_TOOLS_DOWNLOADS, when set, is a directory that keeps every checked download under its
# sha256: a download found there is not fetched again, and is checked against the lock like any
# other. CI restores it from actions/cache (.github/actions/install-tools), so a job whose lock
# did not change installs without the network, and an outage of a release host cannot fail it.
# An OCI artifact is always pulled, since its signature is verified online.
#
# A tool the pipeline builds from its upstream's source (infra/tools/source-builds.lock) has the url
# oci://ghcr.io/getloopscale/loopruntime-tools-<name>@sha256:<digest> and the unpack oci:<file>:
# an OCI artifact that .github/workflows/tool-builds.yml publishes and signs keyless. It is
# installed only once cosign has verified that signature for tool-builds.yml on develop and
# GitHub's OIDC issuer, and the file pulled by its digest has the lock's sha256. cosign and oras
# come from the same lock when it pins them for the platform (verified like any download first),
# or else from PATH.
set -euo pipefail

usage="usage: $0 <tools.lock> <destination> [linux/amd64|linux/arm64]"
lock="${1:?$usage}"
dest="${2:?$usage}"
die() { printf 'install-tools: %s\n' "$*" >&2; exit 1; }

if (( $# >= 3 )); then
  platform="$3"
else
  case "$(uname -m)" in
    x86_64 | amd64) platform=linux/amd64 ;;
    aarch64 | arm64) platform=linux/arm64 ;;
    *) die "no tools for machine $(uname -m)" ;;
  esac
fi
case "$platform" in
  linux/amd64 | linux/arm64) ;;
  *) die "unknown platform $platform; $usage" ;;
esac
[[ -r "$lock" ]] || die "cannot read $lock"

names=() versions=() sums=() urls=() unpacks=()
number=0
while IFS= read -r line || [[ -n "$line" ]]; do
  number=$((number + 1))
  [[ -z "${line//[[:space:]]/}" || "$line" == \#* ]] && continue
  IFS=$'\t' read -r -a field <<<"$line"
  (( ${#field[@]} == 6 )) || die "$lock:$number: ${#field[@]} fields, want 6 separated by TAB: name version platform sha256 url unpack"
  name="${field[0]}" version="${field[1]}" for="${field[2]}" sum="${field[3]}" url="${field[4]}" unpack="${field[5]}"
  [[ -n "$version" && "$version" != latest ]] || die "$lock:$number: $name has no fixed version"
  [[ "$sum" =~ ^[0-9a-f]{64}$ ]] || die "$lock:$number: $name $version has no sha256"
  if [[ "$url" == oci://* ]]; then
    [[ "$url" =~ ^oci://ghcr\.io/getloopscale/loopruntime-tools-[a-z0-9-]+@sha256:[0-9a-f]{64}$ ]] ||
      die "$lock:$number: $name $version: an OCI artifact must be ghcr.io/getloopscale/loopruntime-tools-<name>@sha256:<digest>, not ${url#oci://}"
    [[ "$unpack" == oci:?* ]] || die "$lock:$number: $name $version: an OCI artifact's unpack must be oci:<file>, not $unpack"
  else
    [[ "$url" == https://* ]] || die "$lock:$number: $name $version is not downloaded over HTTPS"
    [[ "$unpack" == - || "$unpack" == tar.gz:?* || "$unpack" == zip:awscli ]] ||
      die "$lock:$number: $name $version: unpack must be -, tar.gz:<path> or zip:awscli, not $unpack"
  fi
  case "$for" in
    linux/amd64 | linux/arm64) ;;
    *) die "$lock:$number: $name $version: unknown platform $for" ;;
  esac
  [[ "$for" == "$platform" ]] || continue
  for seen in "${names[@]}"; do
    [[ "$seen" != "$name" ]] || die "$lock:$number: $name appears twice for $platform"
  done
  names+=("$name") versions+=("$version") sums+=("$sum") urls+=("$url") unpacks+=("$unpack")
done <"$lock"
(( ${#names[@]} > 0 )) || die "$lock pins no tool for $platform"

mark="$dest/tools.lock.sha256"
lock_sum="$(sha256sum "$lock" | cut -d' ' -f1)"
if [[ -f "$mark" && "$(cat "$mark")" == "$lock_sum" ]]; then
  present=true
  for name in "${names[@]}"; do
    [[ -x "$dest/$name" ]] || present=false
  done
  if [[ "$present" == true ]]; then
    printf 'install-tools: %s already holds the tools of this lock (%s)\n' "$dest" "$lock_sum" >&2
    exit 0
  fi
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# The identity tool-builds.yml signs with on develop, and the issuer of GitHub's OIDC tokens.
oci_identity=https://github.com/getloopscale/loop-runtime/.github/workflows/tool-builds.yml@refs/heads/develop
oci_issuer=https://token.actions.githubusercontent.com
oci=false
for i in "${!names[@]}"; do [[ "${urls[$i]}" != oci://* ]] || oci=true; done

# Every download is checked before the first tool is installed.
for i in "${!names[@]}"; do
  [[ "${urls[$i]}" != oci://* ]] || continue
  file="$work/$i.download"
  kept="${INSTALL_TOOLS_DOWNLOADS:+$INSTALL_TOOLS_DOWNLOADS/${sums[$i]}}"
  if [[ -n "$kept" && -f "$kept" ]]; then
    cp "$kept" "$file"
    from="the kept download $kept"
  else
    curl -fsSL --retry 3 --connect-timeout 10 --max-time 600 -o "$file" "${urls[$i]}" ||
      die "${names[$i]} ${versions[$i]}: cannot download ${urls[$i]}"
    from="${urls[$i]}"
  fi
  got="$(sha256sum "$file" | cut -d' ' -f1)"
  [[ "$got" == "${sums[$i]}" ]] ||
    die "${names[$i]} ${versions[$i]}: sha256 of $from is $got, the lock says ${sums[$i]}"
  if [[ -n "$kept" && ! -f "$kept" ]]; then
    mkdir -p "$INSTALL_TOOLS_DOWNLOADS"
    cp "$file" "$kept.partial.$$"
    mv "$kept.partial.$$" "$kept"
  fi
done

# Places tool $1 (checked) into directory $2.
place() {
  local i=$1 to=$2 name="${names[$1]}" file="$work/$1.download" unpack="${unpacks[$1]}" member
  mkdir -p "$to"
  case "$unpack" in
    - | oci:*)
      install -m 0755 "$file" "$to/$name"
      ;;
    tar.gz:*)
      member="${unpack#tar.gz:}"
      mkdir -p "$work/$i"
      tar -xzf "$file" -C "$work/$i" "$member" || die "$name ${versions[$i]}: no $member in the archive"
      install -m 0755 "$work/$i/$member" "$to/$name"
      ;;
    zip:awscli)
      command -v unzip >/dev/null || die "$name ${versions[$i]}: unzip is required"
      unzip -q "$file" -d "$work/$i"
      "$work/$i/aws/install" --install-dir "$to/aws-cli" --bin-dir "$to" --update >/dev/null
      ;;
  esac
}

if [[ "$oci" == true ]]; then
  # cosign and oras of this lock, already checked, go first on PATH for the OCI artifacts.
  for i in "${!names[@]}"; do
    case "${names[$i]}" in cosign | oras) place "$i" "$work/oci-bin" ;; esac
  done
  PATH="$work/oci-bin:$PATH"
  for tool in cosign oras; do
    command -v "$tool" >/dev/null ||
      die "installing an OCI artifact needs $tool, which neither $lock pins for $platform nor PATH has"
  done
  for i in "${!names[@]}"; do
    [[ "${urls[$i]}" == oci://* ]] || continue
    ref="${urls[$i]#oci://}" member="${unpacks[$i]#oci:}"
    cosign verify --certificate-identity "$oci_identity" --certificate-oidc-issuer "$oci_issuer" "$ref" >"$work/$i.verify" 2>&1 ||
      die "${names[$i]} ${versions[$i]}: the signature of $ref does not verify for $oci_identity: $(tail -n 3 "$work/$i.verify")"
    oras pull --output "$work/$i.oci" "$ref" >"$work/$i.pull" 2>&1 ||
      die "${names[$i]} ${versions[$i]}: cannot pull $ref: $(tail -n 3 "$work/$i.pull")"
    [[ -f "$work/$i.oci/$member" ]] || die "${names[$i]} ${versions[$i]}: $ref has no file $member"
    got="$(sha256sum "$work/$i.oci/$member" | cut -d' ' -f1)"
    [[ "$got" == "${sums[$i]}" ]] ||
      die "${names[$i]} ${versions[$i]}: sha256 of $member in $ref is $got, the lock says ${sums[$i]}"
    mv "$work/$i.oci/$member" "$work/$i.download"
  done
fi

mkdir -p "$dest"
for i in "${!names[@]}"; do
  place "$i" "$dest"
  printf 'install-tools: %s %s\n' "${names[$i]}" "${versions[$i]}" >&2
done
printf '%s\n' "$lock_sum" >"$mark"
