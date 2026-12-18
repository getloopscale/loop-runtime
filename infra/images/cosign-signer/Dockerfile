# loop-runtime-cosign-signer: Alpine image with cosign baked in.
# Used by the sign-image Argo Workflow step to sign user-built container images.
#
# cosign is BUILT HERE FROM SOURCE (#441). The upstream release binary pins the Go
# toolchain and the module versions of its release day: v2.6.5 carried 38 fixable
# HIGH/CRITICAL findings (stdlib, x/crypto, x/net, grpc, fulcio, rekor, …). Building
# the verified tag commit with the current Go toolchain, and with each vulnerable
# module raised to the first release that fixes it, removes them. The pin is a source
# commit, checked before the build, and every module is verified against the Go
# checksum database — the guarantee the release checksum gave, one step earlier.
#
# Stays on the v2 line: 2026-05-28 (Ralph iter 3) v3 was tried and downgraded, because
# cosign v3 rejects the token client-side after Fulcio GetConfiguration without ever
# calling CreateSigningCertificate. v2 posts SIGSTORE_ID_TOKEN to /api/v2/signingCert.
#
# SEC-006: nothing is downloaded at runtime.
# Security: runs as non-root user 1000, no privilege escalation.
FROM mirror.gcr.io/library/golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS cosign-build

# Tag v2.6.5 of github.com/sigstore/cosign. A tag can be moved; the commit cannot, so
# the build refuses any checkout that is not this commit.
ARG COSIGN_TAG=v2.6.5
ARG COSIGN_COMMIT=3e82f50a2839855693aacf7b3d0e7e2f30774cb4
# Each module raised to the first release that fixes the findings trivy reports for
# this tag (measured 2026-09-29; go-openapi/swag on 2026-12-12, #487; x/net, x/crypto and
# x/mod on 2026-12-16, #655; go-chi/chi on 2026-12-18, #748). Exact
# versions keep the build reproducible; x/net and x/text are raised by what these
# require (grpc needs x/net >= 0.58), so pinning them lower is refused by Go. A pin
# is never below what another pin requires (grpc v1.83.2 needs otel >= v1.44.0,
# fulcio v1.8.6 needs docker/cli >= v29.4.0): Go refuses the lower one.
ARG COSIGN_DEP_FIXES="\
github.com/docker/cli@v29.4.0+incompatible \
github.com/go-jose/go-jose/v4@v4.1.6 \
github.com/go-chi/chi/v5@v5.3.0 \
github.com/go-openapi/swag@v0.27.1 \
github.com/go-openapi/swag/yamlutils@v0.27.1 \
github.com/klauspost/compress@v1.20.2 \
github.com/sigstore/fulcio@v1.8.6 \
github.com/sigstore/rekor@v1.5.2 \
go.opentelemetry.io/otel/sdk@v1.44.0 \
go.opentelemetry.io/otel@v1.44.0 \
golang.org/x/crypto@v0.60.0 \
golang.org/x/mod@v0.42.0 \
golang.org/x/net@v0.64.0 \
google.golang.org/grpc@v1.83.2"

RUN apk add --no-cache git \
    && git clone --depth 1 --branch "${COSIGN_TAG}" https://github.com/sigstore/cosign.git /src/cosign \
    && test "$(git -C /src/cosign rev-parse HEAD)" = "${COSIGN_COMMIT}"

WORKDIR /src/cosign
RUN go get ${COSIGN_DEP_FIXES} && go mod tidy
# No -X version injection (the ldflag-symbols gate only accepts symbols of this
# repository); the release and commit are carried by the OCI labels below.
RUN CGO_ENABLED=0 GOFLAGS=-mod=readonly go build -trimpath \
      -ldflags "-s -w" -o /out/cosign ./cmd/cosign \
    && /out/cosign version >/dev/null

FROM mirror.gcr.io/library/alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2

ARG COSIGN_TAG=v2.6.5
ARG COSIGN_COMMIT=3e82f50a2839855693aacf7b3d0e7e2f30774cb4

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime" \
      org.opencontainers.image.title="loopruntime-cosign-signer" \
      org.opencontainers.image.description="Cosign image signer for LoopRuntime build pipeline, built from sigstore/cosign@${COSIGN_COMMIT}" \
      io.loop-runtime.cosign.release="${COSIGN_TAG}" \
      io.loop-runtime.cosign.revision="${COSIGN_COMMIT}"

COPY --from=cosign-build /out/cosign /usr/local/bin/cosign

# OS_PATCH_RUN changes on every publish (build-publish.yml passes the run id), so the
# `apk upgrade` layer below is never served from the build cache and carries the Alpine
# fixes of the build day (#748). Local builds keep the default and may reuse the layer.
ARG OS_PATCH_RUN=local
RUN echo "patching OS packages for run ${OS_PATCH_RUN}" && apk upgrade --no-cache && apk add --no-cache ca-certificates \
    && adduser -D -u 1000 loop-runtime

USER 1000
ENTRYPOINT ["/bin/sh"]
