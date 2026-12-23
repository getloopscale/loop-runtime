# loop-runtime-clone-runner: Alpine image with build-object + source-unpack.
#
# The clone CWT downloads the source archive with build-object
# (api/cmd/build-object) and hands it to source-unpack (api/cmd/source-unpack),
# which refuses it unless its SHA-256 and length match what the API recorded and
# extracts it with the platform's safe extractor. The cache CWTs save and restore
# the dependency cache with build-object. The build context is the repository
# root, for those two binaries.
#
# There is no Git in it, and no MinIO client: mc is AGPL-3.0 and build-object,
# which signs with the AWS credential chain of api/internal/objectstore, took
# its place (#1283).
#
# SEC-004 still holds: nothing is downloaded at runtime.
# Security: runs as non-root user 1000 (loop-runtime).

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

# build-object needs api/internal/objectstore and the public modules it imports
# (minio-go, Apache-2.0, signs the requests). Go loads only the modules that
# provide those packages, so the private modules api/go.mod also lists are never
# fetched; go.sum and the checksum database verify what is.
FROM mirror.gcr.io/library/golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS build-object-build
WORKDIR /src
COPY api/go.mod api/go.sum ./api/
COPY pkg/go.mod ./pkg/
COPY operators/api/go.mod ./operators/api/
COPY api/internal/objectstore ./api/internal/objectstore
COPY api/cmd/build-object ./api/cmd/build-object
WORKDIR /src/api
RUN CGO_ENABLED=0 GOWORK=off GOFLAGS=-mod=readonly go build -trimpath \
      -ldflags "-s -w" -o /out/build-object ./cmd/build-object

FROM mirror.gcr.io/library/alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime" \
      org.opencontainers.image.title="loopruntime-clone-runner"

COPY --from=build-object-build /out/build-object /usr/local/bin/build-object
COPY --from=source-unpack-build /out/source-unpack /usr/local/bin/source-unpack

# OS_PATCH_RUN changes on every publish (build-publish.yml passes the run id), so the
# `apk upgrade` layer below is never served from the build cache and carries the Alpine
# fixes of the build day (#748). Local builds keep the default and may reuse the layer.
ARG OS_PATCH_RUN=local
RUN echo "patching OS packages for run ${OS_PATCH_RUN}" && apk upgrade --no-cache && apk add --no-cache ca-certificates \
    && adduser -D -u 1000 loop-runtime

USER 1000
ENTRYPOINT ["/bin/sh"]
