# loop-runtime-syft-scanner: Alpine image with syft baked in.
# Used by the sbom-{app} Argo Workflow step (Sprint 6 / T1.1) to scan
# signed container images and produce CycloneDX SBOMs.
#
# syft is BUILT HERE FROM SOURCE (#441). The upstream release binary is compiled with
# the Go toolchain of its release day, so even the newest one (v1.52.0) carried 11
# fixable HIGH findings in the Go standard library. Building the verified tag commit
# with the current Go toolchain removes them without waiting for an upstream release.
# The pin is a source commit, checked before the build, and the module graph is
# verified against the Go checksum database — the guarantee the release checksum gave.
#
# SEC-006: nothing is downloaded at runtime.
# Output: CycloneDX JSON written to /tmp (caller uploads to S3).
# Security: runs as non-root user 1000, no privilege escalation.
FROM mirror.gcr.io/library/golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS syft-build

# Tag v1.57.2 of github.com/anchore/syft. A tag can be moved; the commit cannot, so
# the build refuses any checkout that is not this commit.
ARG SYFT_TAG=v1.57.2
ARG SYFT_COMMIT=1a72047fd46c72e0a12ee77e24b23d2316753d08

RUN apk add --no-cache git \
    && git clone --depth 1 --branch "${SYFT_TAG}" https://github.com/anchore/syft.git /src/syft \
    && test "$(git -C /src/syft rev-parse HEAD)" = "${SYFT_COMMIT}"

WORKDIR /src/syft
# golang.org/x/net raised to the first release that fixes CVE-2026-97044 and CVE-2026-97047,
# which trivy reports for this tag (#655); Go raises golang.org/x/crypto to what it requires.
ARG SYFT_DEP_FIXES="golang.org/x/net@v0.64.0"
RUN go get ${SYFT_DEP_FIXES} && go mod tidy
# No -X version injection (the ldflag-symbols gate only accepts symbols of this
# repository); the release and commit are carried by the OCI labels below.
RUN CGO_ENABLED=0 GOFLAGS=-mod=readonly go build -trimpath \
      -ldflags "-s -w" -o /out/syft ./cmd/syft \
    && /out/syft --help >/dev/null

FROM mirror.gcr.io/library/alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2

ARG SYFT_TAG=v1.57.2
ARG SYFT_COMMIT=1a72047fd46c72e0a12ee77e24b23d2316753d08

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime" \
      org.opencontainers.image.title="loopruntime-syft-scanner" \
      org.opencontainers.image.description="syft SBOM scanner for LoopRuntime build pipeline, built from anchore/syft@${SYFT_COMMIT}" \
      io.loop-runtime.syft.release="${SYFT_TAG}" \
      io.loop-runtime.syft.revision="${SYFT_COMMIT}"

COPY --from=syft-build /out/syft /usr/local/bin/syft

# OS_PATCH_RUN changes on every publish (build-publish.yml passes the run id), so the
# `apk upgrade` layer below is never served from the build cache and carries the Alpine
# fixes of the build day (#748). Local builds keep the default and may reuse the layer.
ARG OS_PATCH_RUN=local
RUN echo "patching OS packages for run ${OS_PATCH_RUN}" && apk upgrade --no-cache && apk add --no-cache ca-certificates aws-cli \
    && adduser -D -u 1000 loop-runtime

USER 1000
ENTRYPOINT ["/bin/sh"]
