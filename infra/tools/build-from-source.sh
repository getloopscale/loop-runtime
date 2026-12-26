#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# build-from-source.sh <source-builds.lock> <name> <linux/amd64|linux/arm64> <out-dir>
#
# Builds one tool of infra/tools/source-builds.lock from its upstream's tag, reproducibly, into
# <out-dir>: the binary, its licenses under licenses/, go-mod.diff (what changed in the upstream's
# go.mod and go.sum) and source.env (repository, tag, commit, Go and x/net versions) for the
# artifact's annotations. Run it in CI only (tool-builds.yml), never on a workstation or the VPS.
#
# The upstream source is fetched at the lock's commit, which must be what the tag points to on
# GitHub; a tag the lock marks signed must be a tag object GitHub reports verified. The only change
# to the upstream module is x/net at $xnet_version (go get, so the minimum versions x/net itself
# requires come with it). The build is the same bytes wherever it runs: Go $go_version from its
# checksummed archive, GOTOOLCHAIN=local, CGO_ENABLED=0, -trimpath, -buildvcs=false, an empty build
# ID and ldflags made only of the lock and the commit's own date. Needs bash, curl, git, jq,
# sha256sum and tar.
set -euo pipefail

usage="usage: $0 <source-builds.lock> <name> <linux/amd64|linux/arm64> <out-dir>"
lock="${1:?$usage}" want="${2:?$usage}" platform="${3:?$usage}" out="${4:?$usage}"
die() { printf 'build-from-source: %s\n' "$*" >&2; exit 1; }

go_version=1.27.5
# go1.27.5.linux-amd64.tar.gz, from https://go.dev/dl/?mode=json on 2026-12-26. The builder is
# amd64 and cross-compiles arm64.
go_sha256=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91
xnet_version=v0.64.0

case "$platform" in
  linux/amd64 | linux/arm64) arch=${platform#linux/} ;;
  *) die "unknown platform $platform; $usage" ;;
esac
[[ "$(uname -m)" == x86_64 ]] || die "the builder must be linux/amd64 (the Go archive pinned here is)"

line=""
while IFS= read -r l || [[ -n "$l" ]]; do
  [[ -z "${l//[[:space:]]/}" || "$l" == \#* ]] && continue
  [[ "${l%%$'\t'*}" == "$want" ]] && line=$l
done <"$lock"
[[ -n "$line" ]] || die "$lock has no line for $want"
IFS=$'\t' read -r -a f <<<"$line"
(( ${#f[@]} == 9 )) || die "$lock: $want has ${#f[@]} fields, want 9"
name=${f[0]} version=${f[1]} repo=${f[2]} tag=${f[3]} commit=${f[4]} signature=${f[5]} package=${f[6]} build_tags=${f[7]} licenses=${f[8]}
[[ "$repo" =~ ^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$ ]] || die "$want: repository $repo is not owner/name"
[[ "$commit" =~ ^[0-9a-f]{40}$ ]] || die "$want: commit $commit is not a full SHA"
[[ "$signature" == signed || "$signature" == none ]] || die "$want: tag_signature must be signed or none, not $signature"

api() {
  curl -fsSL --retry 3 -H 'Accept: application/vnd.github+json' ${GITHUB_TOKEN:+-H "Authorization: Bearer $GITHUB_TOKEN"} "https://api.github.com/repos/$repo/$1"
}
ref=$(api "git/ref/tags/$tag") || die "$want: cannot read tag $tag of $repo"
type=$(jq -r .object.type <<<"$ref") sha=$(jq -r .object.sha <<<"$ref")
if [[ "$type" == tag ]]; then
  object=$(api "git/tags/$sha") || die "$want: cannot read the tag object of $tag"
  target=$(jq -r .object.sha <<<"$object")
  verified=$(jq -r .verification.verified <<<"$object")
else
  target=$sha verified=false
fi
[[ "$target" == "$commit" ]] || die "$want: tag $tag of $repo points to $target, the lock says $commit"
if [[ "$signature" == signed && "$verified" != true ]]; then
  die "$want: the lock says tag $tag is signed, and GitHub does not report its signature verified"
fi

work=$(mktemp -d)
# Go keeps its module cache read-only.
trap 'chmod -R u+w "$work" && rm -rf "$work"' EXIT
curl -fsSL --retry 3 -o "$work/go.tgz" "https://go.dev/dl/go$go_version.linux-amd64.tar.gz"
echo "$go_sha256  $work/go.tgz" | sha256sum -c --quiet - || die "the Go $go_version archive does not have the pinned sha256"
tar -xzf "$work/go.tgz" -C "$work"
export PATH="$work/go/bin:$PATH" GOTOOLCHAIN=local GOPATH="$work/gopath" GOCACHE="$work/gocache" GOMODCACHE="$work/gomod"
# GOWORK=off: the upstream module alone (Prometheus has a go.work), as its release builds it.
export GOFLAGS=-mod=mod GOWORK=off
[[ "$(go env GOVERSION)" == "go$go_version" ]] || die "go is $(go env GOVERSION), not go$go_version"

src="$work/src"
git init -q "$src"
git -C "$src" fetch -q --depth 1 "https://github.com/$repo" "$commit"
git -C "$src" -c advice.detachedHead=false switch -q --detach FETCH_HEAD
[[ "$(git -C "$src" rev-parse HEAD)" == "$commit" ]] || die "$want: the fetched commit is not $commit"
commit_unix=$(git -C "$src" log -1 --format=%ct)

(cd "$src" && go get "golang.org/x/net@$xnet_version" >/dev/null) || die "$want: go get golang.org/x/net@$xnet_version failed"
mkdir -p "$out/licenses"
git -C "$src" diff -- go.mod go.sum >"$out/go-mod.diff"
grep -q "golang.org/x/net $xnet_version" "$src/go.mod" || die "$want: go.mod does not require x/net $xnet_version after go get"

date_utc() { TZ=UTC date -u -d "@$commit_unix" "+$1"; }
case "$name" in
  promtool)
    p=github.com/prometheus/common/version
    ldflags="-X $p.Version=$version -X $p.Revision=$commit -X $p.Branch=HEAD -X $p.BuildUser=loop-runtime@tool-builds -X $p.BuildDate=$(date_utc %Y%m%d-%H:%M:%S)"
    ;;
  task) ldflags="" ;;
  helmfile)
    p=go.szostok.io/version
    ldflags="-X $p.version=v$version -X $p.buildDate=$(date_utc %Y-%m-%dT%H:%M:%SZ) -X $p.commit=$commit -X $p.commitDate=$(date_utc %Y-%m-%dT%H:%M:%SZ) -X $p.dirtyBuild=false"
    ;;
  *) die "$want: no ldflags known for $name; add them here" ;;
esac
tags=()
[[ "$build_tags" == - ]] || tags=(-tags "$build_tags")
(cd "$src" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -buildvcs=false "${tags[@]}" \
  -ldflags "-s -w -buildid= $ldflags" -o "$out/$name" "$package") || die "$want: go build failed"

IFS=, read -r -a files <<<"$licenses"
for l in "${files[@]}"; do
  [[ -f "$src/$l" ]] || die "$want: $repo has no $l at $commit"
  cp "$src/$l" "$out/licenses/$l"
done
cat >"$out/source.env" <<EOF
name=$name
version=$version
repository=https://github.com/$repo
tag=$tag
commit=$commit
go=go$go_version
xnet=$xnet_version
platform=$platform
EOF
printf 'build-from-source: %s %s %s sha256 %s\n' "$name" "$version" "$platform" "$(sha256sum "$out/$name" | cut -d' ' -f1)" >&2
