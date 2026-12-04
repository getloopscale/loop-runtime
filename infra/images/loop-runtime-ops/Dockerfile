# loop-runtime-ops with kubectl: the image the platform operator runs a DatabaseRestore in
# (operators/internal/platform/databaserestore_controller.go). `restore database` drives the
# temporary cluster and the database pods through kubectl, with the in-cluster credentials of
# the cluster's restore service account.
#
# kubectl is the release binary, pinned by version and sha256 and checked before it is copied:
# nothing is downloaded at runtime. Its minor version follows the clusters' (1.34).
# Runs as the distroless non-root user (65532).
FROM mirror.gcr.io/library/golang:1.26.11-alpine3.23@sha256:23f198931d4bd83b4f5a613bd75656257ae8bf832dcbc2db80e1050b5219ca2a AS builder
WORKDIR /workspace

ENV GOWORK=off
ENV GOPRIVATE=github.com/getloopscale/*

# loop-runtime-contracts is a pinned private module (through pkg). Fetched with GOPRIVATE and
# a buildx --secret token, never baked in a layer. git is required for the module fetch, curl
# for the kubectl download below.
RUN apk add --no-cache git curl

COPY pkg/go.mod pkg/go.sum ./pkg/
COPY infra/scripts/go.mod infra/scripts/go.sum ./infra/scripts/
COPY cmd/loop-runtime-ops/go.mod cmd/loop-runtime-ops/go.sum ./cmd/loop-runtime-ops/

# Host that serves the private getloopscale modules to the token path below. build-publish.yml
# passes the company forge here when the repository variable FORGE_HOST is set.
ARG GOMOD_GIT_HOST=github.com
RUN --mount=type=cache,target=/root/go/pkg/mod \
    --mount=type=secret,id=gomod_token \
    sh -c 'if [ -s /run/secrets/gomod_token ]; then \
      git config --global url."https://x-access-token:$(cat /run/secrets/gomod_token)@${GOMOD_GIT_HOST}/getloopscale/".insteadOf "https://github.com/getloopscale/"; \
    fi' \
    && cd cmd/loop-runtime-ops && go mod download

COPY pkg/ ./pkg/
COPY infra/scripts/ ./infra/scripts/
COPY cmd/loop-runtime-ops/ ./cmd/loop-runtime-ops/

RUN --mount=type=cache,target=/root/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cd cmd/loop-runtime-ops && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /loop-runtime-ops .

# A checksum that does not match fails the pipe, and with it the build.
SHELL ["/bin/ash", "-eo", "pipefail", "-c"]
ARG KUBECTL_VERSION=v1.34.13
ARG KUBECTL_SHA256=b4bb494e9466a7a94bb851414548bc0d3e2f8da90757e6eccc3371e648648591
RUN curl -fsSL -o /kubectl "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/amd64/kubectl" \
    && echo "${KUBECTL_SHA256}  /kubectl" | sha256sum -c - \
    && chmod 0755 /kubectl

FROM gcr.io/distroless/static-debian12:nonroot@sha256:f5b485ea962d9bd1186b2f6b3a061191539b905b82ec395de78cbfae51f20e35

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime"
LABEL org.opencontainers.image.title="loop-runtime-ops"
LABEL org.opencontainers.image.description="LoopRuntime operations CLI with kubectl, for database restores"

COPY --from=builder /loop-runtime-ops /usr/local/bin/loop-runtime-ops
COPY --from=builder /kubectl /usr/local/bin/kubectl

ENTRYPOINT ["loop-runtime-ops"]
