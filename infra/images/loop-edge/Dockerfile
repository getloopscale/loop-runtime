# loop-edge: the Caddy that serves tenants' custom domains, and the edge resolver the
# chart runs beside it.
#
# The build context is the repository root, for the resolver (api/cmd/edge-resolver). Caddy
# is stock Caddy plus one module, the Redis storage of github.com/pberkel/caddy-storage-redis.
# A fleet of Caddy instances shares its certificates through its storage, and the storage Caddy
# ships with is a directory. With this module the certificates and the locks that keep two
# instances from asking for the same certificate live in the platform's Valkey
# (docs/decisions/2026-11-26-customer-domains-at-the-edge.md).
#
# Both versions are exact. xcaddy resolves them through the Go module proxy and checks every
# module against the Go checksum database, so a tag moved after its first use fails the build.
# The module needs Caddy v2.11.1 or newer (its README, read on 2026-11-27).
FROM mirror.gcr.io/library/caddy:2.11.9-builder@sha256:409a9e515de42fb07fda78ac23b0c37f75d6a039858c399cad3de5c1c97eeeeb AS build

ARG CADDY_VERSION=v2.11.9
ARG STORAGE_REDIS_VERSION=v1.9.0
# Caddy v2.11.9 requires golang.org/x/net v0.60.0, which trivy reports for CVE-2026-78661
# (HIGH, fixed in v0.62.0; measured 2026-11-27), and v0.62.0 for CVE-2026-97044 and
# CVE-2026-97047 (HIGH, fixed in v0.64.0; measured 2026-12-17). Drop this when a Caddy release
# requires v0.64.0 or newer. The builder's digest above carries Go 1.27.5, which fixes the
# standard library's CVE-2026-97044 to 97053 that Go 1.27.4 had.
ARG X_NET_VERSION=v0.64.0
# Caddy v2.11.9 requires github.com/klauspost/compress v1.20.1, which trivy reports for
# CVE-2026-116591 (HIGH, fixed in v1.20.2; measured 2026-12-11). Drop this when a Caddy
# release requires v1.20.2 or newer.
ARG COMPRESS_VERSION=v1.20.2

# The builder image sets XCADDY_SETCAP=1, which makes xcaddy give the binary the
# cap_net_bind_service file capability. Caddy listens on unprivileged ports here, and a
# container that runs with no capability and no privilege escalation cannot start a binary
# that carries one.
RUN XCADDY_SETCAP=0 xcaddy build "${CADDY_VERSION}" \
      --with "github.com/pberkel/caddy-storage-redis@${STORAGE_REDIS_VERSION}" \
      --replace "golang.org/x/net=golang.org/x/net@${X_NET_VERSION}" \
      --replace "github.com/klauspost/compress=github.com/klauspost/compress@${COMPRESS_VERSION}" \
      --output /out/caddy \
    && /out/caddy version \
    && /out/caddy list-modules | grep -q '^caddy.storage.redis$'

# The edge resolver answers Caddy's "which cell serves this host?" from the routes store the
# API writes, so the fleet keeps serving custom domains while the API is down (#1632). It
# imports two packages of api/ and public modules only: the go.mod files are copied for
# module resolution, and the build downloads through the Go module proxy, checked against
# api/go.sum.
FROM mirror.gcr.io/library/golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS resolver-build
WORKDIR /src
COPY api/go.mod api/go.sum ./api/
COPY pkg/go.mod ./pkg/
COPY operators/api/go.mod ./operators/api/
COPY api/internal/edgeresolver ./api/internal/edgeresolver
COPY api/internal/builds/cloudfrontkvs ./api/internal/builds/cloudfrontkvs
COPY api/cmd/edge-resolver ./api/cmd/edge-resolver
WORKDIR /src/api
RUN CGO_ENABLED=0 GOWORK=off GOFLAGS=-mod=readonly go build -trimpath \
      -ldflags "-s -w" -o /out/edge-resolver ./cmd/edge-resolver

FROM mirror.gcr.io/library/alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2

ARG CADDY_VERSION=v2.11.9
ARG STORAGE_REDIS_VERSION=v1.9.0

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime" \
      org.opencontainers.image.title="loopedge" \
      io.loop-runtime.caddy.version="${CADDY_VERSION}" \
      io.loop-runtime.caddy-storage-redis.version="${STORAGE_REDIS_VERSION}"

COPY --from=build /out/caddy /usr/bin/caddy
COPY --from=resolver-build /out/edge-resolver /usr/bin/edge-resolver

# Caddy listens on unprivileged ports (the chart sets http_port and https_port), so the
# binary needs no capability and the image no root.
# OS_PATCH_RUN changes on every publish (build-publish.yml passes the run id), so the
# `apk upgrade` layer below is never served from the build cache and carries the Alpine
# fixes of the build day (#748). Local builds keep the default and may reuse the layer.
ARG OS_PATCH_RUN=local
RUN echo "patching OS packages for run ${OS_PATCH_RUN}" && apk upgrade --no-cache && apk add --no-cache ca-certificates \
    && adduser -D -u 1000 loop-edge

USER 1000
ENTRYPOINT ["/usr/bin/caddy"]
CMD ["run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"]
