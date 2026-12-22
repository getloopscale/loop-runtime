# loop-runtime-clone-runner: Alpine image with mc (MinIO client) + source-unpack.
#
# It is the platform's ONE image that carries mc: the clone CWT downloads source
# archives with it, the cache CWTs save and restore build caches with it, and the
# MinIO chart's bucket/user jobs and the lifecycle job run their mc scripts in it.
#
# There is no Git in it. The clone CWT hands the downloaded archive to
# source-unpack (api/cmd/source-unpack), which refuses it unless its SHA-256 and
# length match what the API recorded and extracts it with the platform's safe
# extractor. The build context is the repository root, for that one binary.
#
# mc is BUILT HERE FROM SOURCE (#394). MinIO withdrew every binary channel of its
# community edition: dl.min.io answers 410, the quay.io/minio and Docker Hub
# minio/mc repositories no longer serve images, and github.com/minio/mc is
# distributed as source only. The pin is therefore a source commit, verified before
# the build, and the module graph is checked against the Go checksum database —
# the same guarantee the old binary sha256 gave, one step earlier in the chain.
#
# jq is there for the MinIO lifecycle job, which reads and writes lifecycle rules as
# JSON and keeps the rules it does not manage.
#
# SEC-004 still holds: nothing is downloaded at runtime.
# Security: runs as non-root user 1000 (loop-runtime).
FROM mirror.gcr.io/library/golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS mc-build

# Tag RELEASE.2025-08-13T08-35-41Z of github.com/minio/mc. A tag can be moved; the
# commit cannot, so the build refuses any checkout that is not this commit.
ARG MC_TAG=RELEASE.2025-08-13T08-35-41Z
ARG MC_COMMIT=7394ce0dd2a80935aded936b09fa12cbb3cb8096
# The source is archived, so no upstream release will raise these. Each module is
# raised to the first release that fixes the findings trivy reports for this tag
# (measured 2026-09-29, #441; x/net and x/crypto on 2026-12-16, #655). Exact versions keep
# the build reproducible; x/net
# and x/text are raised by what these require (grpc needs x/net >= 0.58).
ARG MC_DEP_FIXES="\
github.com/klauspost/compress@v1.20.2 \
github.com/prometheus/prometheus@v0.311.3 \
golang.org/x/crypto@v0.60.0 \
golang.org/x/net@v0.64.0 \
google.golang.org/grpc@v1.83.2"

RUN apk add --no-cache git \
    && git clone --depth 1 --branch "${MC_TAG}" https://github.com/minio/mc.git /src/mc \
    && test "$(git -C /src/mc rev-parse HEAD)" = "${MC_COMMIT}"

WORKDIR /src/mc
RUN go get ${MC_DEP_FIXES} && go mod tidy
# No -X version injection (see infra/images/minio/Dockerfile): the release and
# commit are carried by the OCI labels below.
RUN CGO_ENABLED=0 GOFLAGS=-mod=readonly go build -trimpath \
      -ldflags "-s -w" -o /out/mc . \
    && /out/mc --version

# source-unpack uses the standard library and two packages of api/ only: the go.mod
# files are copied for module resolution, and nothing is downloaded.
FROM mirror.gcr.io/library/golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS source-unpack-build
WORKDIR /src
COPY api/go.mod api/go.sum ./api/
COPY pkg/go.mod ./pkg/
COPY operators/api/go.mod ./operators/api/
COPY api/internal/archive ./api/internal/archive
COPY api/internal/sourcearchive ./api/internal/sourcearchive
COPY api/cmd/source-unpack ./api/cmd/source-unpack
WORKDIR /src/api
RUN CGO_ENABLED=0 GOWORK=off GOPROXY=off GOFLAGS=-mod=readonly go build -trimpath \
      -ldflags "-s -w" -o /out/source-unpack ./cmd/source-unpack

FROM mirror.gcr.io/library/alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2

ARG MC_TAG=RELEASE.2025-08-13T08-35-41Z
ARG MC_COMMIT=7394ce0dd2a80935aded936b09fa12cbb3cb8096

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime" \
      org.opencontainers.image.title="loopruntime-clone-runner" \
      io.loop-runtime.mc.release="${MC_TAG}" \
      io.loop-runtime.mc.revision="${MC_COMMIT}"

# /usr/bin/mc is the path the MinIO chart's jobs call explicitly.
COPY --from=mc-build /out/mc /usr/bin/mc
COPY --from=source-unpack-build /out/source-unpack /usr/local/bin/source-unpack

# OS_PATCH_RUN changes on every publish (build-publish.yml passes the run id), so the
# `apk upgrade` layer below is never served from the build cache and carries the Alpine
# fixes of the build day (#748). Local builds keep the default and may reuse the layer.
ARG OS_PATCH_RUN=local
RUN echo "patching OS packages for run ${OS_PATCH_RUN}" && apk upgrade --no-cache && apk add --no-cache ca-certificates jq \
    && adduser -D -u 1000 loop-runtime

USER 1000
ENTRYPOINT ["/bin/sh"]
