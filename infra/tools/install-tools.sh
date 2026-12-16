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
  [[ "$url" == https://* ]] || die "$lock:$number: $name $version is not downloaded over HTTPS"
  [[ "$unpack" == - || "$unpack" == tar.gz:?* || "$unpack" == zip:awscli ]] ||
    die "$lock:$number: $name $version: unpack must be -, tar.gz:<path> or zip:awscli, not $unpack"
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

# Every download is checked before the first tool is installed.
for i in "${!names[@]}"; do
  file="$work/$i.download"
  curl -fsSL --retry 3 --connect-timeout 10 --max-time 600 -o "$file" "${urls[$i]}" ||
    die "${names[$i]} ${versions[$i]}: cannot download ${urls[$i]}"
  got="$(sha256sum "$file" | cut -d' ' -f1)"
  [[ "$got" == "${sums[$i]}" ]] ||
    die "${names[$i]} ${versions[$i]}: sha256 of ${urls[$i]} is $got, the lock says ${sums[$i]}"
done

mkdir -p "$dest"
for i in "${!names[@]}"; do
  name="${names[$i]}" file="$work/$i.download" unpack="${unpacks[$i]}"
  case "$unpack" in
    -)
      install -m 0755 "$file" "$dest/$name"
      ;;
    tar.gz:*)
      member="${unpack#tar.gz:}"
      mkdir -p "$work/$i"
      tar -xzf "$file" -C "$work/$i" "$member" || die "$name ${versions[$i]}: no $member in the archive"
      install -m 0755 "$work/$i/$member" "$dest/$name"
      ;;
    zip:awscli)
      command -v unzip >/dev/null || die "$name ${versions[$i]}: unzip is required"
      unzip -q "$file" -d "$work/$i"
      "$work/$i/aws/install" --install-dir "$dest/aws-cli" --bin-dir "$dest" --update >/dev/null
      ;;
  esac
  printf 'install-tools: %s %s\n' "$name" "${versions[$i]}" >&2
done
printf '%s\n' "$lock_sum" >"$mark"
