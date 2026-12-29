# loop-runtime-ops: the image the platform operator runs a DatabaseRestore in
# (operators/internal/platform/databaserestore_controller.go). `restore database` drives the
# temporary cluster and the database pods through the Kubernetes API (client-go, exec over
# WebSocket or SPDY), with the in-cluster credentials of the cluster's restore service account.
#
# The image holds this one Go binary and nothing else. It carried kubectl at first, and the
# release kubectl binaries (1.34 to 1.37) failed the Trivy HIGH gate on golang.org/x/net and
# x/text; the module's own go.mod pins fixed versions of both.
# Runs as the distroless non-root user (65532).
FROM mirror.gcr.io/library/golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS builder
WORKDIR /workspace

ENV GOWORK=off
ENV GOPRIVATE=github.com/getloopscale/contracts

# loop-runtime-contracts is a pinned private module (through pkg). Fetched with GOPRIVATE and
# a buildx --secret token, never baked in a layer. git is required for the module fetch.
RUN apk add --no-cache git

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

# The license texts the image carries, as THIRD_PARTY_NOTICES describes: the Go modules the
# binary links (go-licenses), the Go standard library, and the code copied into this repository.
RUN --mount=type=cache,target=/root/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOBIN=/usr/local/bin go install github.com/google/go-licenses/v2@v2.0.1 \
    && cd cmd/loop-runtime-ops && go-licenses check . --disallowed_types=forbidden,restricted,unknown --ignore github.com/getloopscale/ \
    && go-licenses save . --save_path /licenses/modules --ignore github.com/getloopscale/ \
    && mkdir -p /licenses/go && cp "$(go env GOROOT)/LICENSE" /licenses/go/LICENSE
COPY THIRD_PARTY_NOTICES /licenses/THIRD_PARTY_NOTICES

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime"
LABEL org.opencontainers.image.title="loopruntime-ops"
LABEL org.opencontainers.image.description="LoopRuntime operations CLI, for database restores"

COPY --from=builder /loop-runtime-ops /usr/local/bin/loop-runtime-ops
COPY --from=builder /licenses /licenses

ENTRYPOINT ["loop-runtime-ops"]
