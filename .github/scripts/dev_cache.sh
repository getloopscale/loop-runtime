#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# dev_cache.sh inject|extract <dir> <builder>
#
# Moves Go's module and build caches between <dir>/go-mod and <dir>/go-build on the runner and
# the cache mounts of a buildx builder, the ones the Dockerfiles of this repository declare as
# `--mount=type=cache,target=/root/go/pkg/mod` and `target=/root/.cache/go-build`. A cache
# mount that names no id takes its target as id, so a build of the same builder that mounts the
# same targets reads and writes the same caches. dev-image.yml restores <dir> from the Actions
# cache, injects it before the image's build and extracts it after, to save it again.
#
# A stamp file, new each time, keeps BuildKit from reusing the copy steps. `--no-cache` would do
# the same but also hands the steps new, empty cache mounts, which defeats the copy (measured
# with buildx 0.39.1).
set -euo pipefail

mode="${1:?usage: $0 inject|extract <dir> <builder>}"
dir="${2:?usage: $0 inject|extract <dir> <builder>}"
builder="${3:?usage: $0 inject|extract <dir> <builder>}"
busybox=mirror.gcr.io/library/busybox@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
mounts="--mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

case "$mode" in
  inject)
    mkdir -p "$dir/go-mod" "$dir/go-build"
    cat >"$work/Dockerfile" <<EOF
FROM ${busybox}
COPY stamp /stamp
RUN --mount=type=bind,target=/in ${mounts} \\
    cp -a /in/go-mod/. /root/go/pkg/mod/ && cp -a /in/go-build/. /root/.cache/go-build/
EOF
    date +%s%N >"$dir/stamp"
    timeout 300 docker buildx build --builder "$builder" --progress plain -f "$work/Dockerfile" "$dir"
    rm -f "$dir/stamp"
    ;;
  extract)
    cat >"$work/Dockerfile" <<EOF
FROM ${busybox} AS copy
COPY stamp /stamp
RUN ${mounts} \\
    mkdir -p /out/go-mod /out/go-build && cp -a /root/go/pkg/mod/. /out/go-mod/ && cp -a /root/.cache/go-build/. /out/go-build/
FROM scratch
COPY --from=copy /out /
EOF
    rm -rf "$dir/go-mod" "$dir/go-build"
    mkdir -p "$dir"
    date +%s%N >"$work/stamp"
    # The extract through the local exporter hung once until the job's timeout (run
    # 52513817233), cause not read. One tar stream writes a single file, and the bound makes a
    # hang fail in five minutes with its own message.
    timeout 300 docker buildx build --builder "$builder" --progress plain \
      -f "$work/Dockerfile" --output "type=tar,dest=$work/caches.tar" "$work"
    tar -xf "$work/caches.tar" -C "$dir"
    ;;
  *)
    echo "dev_cache.sh: unknown mode '$mode' (inject or extract)" >&2
    exit 2
    ;;
esac
