# loopruntime-heavy-job: the image Go test jobs run in on the heavy-run queue (the ops VPS and
# its EC2 runner, getloopscale/infra-live heavy-test-runner).
#
# Jobs used to run in plain golang:1.26 and find helm and the envtest binaries in the Go build
# cache, where some earlier script had downloaded them: a job passed on the VPS and failed on
# the runner, whose cache started empty (infra-live #287). Every tool a job needs is in here
# instead, pinned and verified:
#
#   - Go 1.26.12 on Debian (the golang:1.26 jobs ran on), by digest, with gcc for -race;
#   - helm and kubectl from infra/tools/tools.lock, each download checked against its sha256 by
#     infra/tools/install-tools.sh, the same versions staging and preprod run;
#   - setup-envtest at the controller-runtime commit the operator-admission job in ci.yml uses,
#     and the envtest binaries of ENVTEST_K8S_VERSION, which setup-envtest checks against the
#     SHA-512 in the pinned release index. KUBEBUILDER_ASSETS points at them.
#
# The envtest values must match the operator-admission job's env in .github/workflows/ci.yml;
# the heavy-job-image job there fails when they drift apart.
#
# Known CVEs of the upstream binaries are accepted one by one, for 30 days, in trivyignore.yaml.
#
# It runs as root: heavy-run mounts the job's caches under /root/.cache. Nothing in it is
# downloaded when a job runs.
FROM mirror.gcr.io/library/golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3

ARG ENVTEST_K8S_VERSION=1.34.1
# controller-runtime v0.24.1, the version operators/go.mod requires.
ARG SETUP_ENVTEST_REF=3be3f1bf2b2fcc6b5c9510d55c6a9972294653d0
# The envtest index at the controller-tools commit that published 1.34.1. Its entries carry the
# SHA-512 setup-envtest checks each archive against; the default index is the one at HEAD,
# which moves.
ARG ENVTEST_INDEX=https://raw.githubusercontent.com/kubernetes-sigs/controller-tools/4ce4f2c70fbd01c6a816c2dd62764f777474c56a/envtest-releases.yaml

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime" \
      org.opencontainers.image.title="loopruntime-heavy-job" \
      org.opencontainers.image.description="Go test job image with pinned helm, kubectl and envtest ${ENVTEST_K8S_VERSION}" \
      io.loop-runtime.envtest.version="${ENVTEST_K8S_VERSION}" \
      io.loop-runtime.setup-envtest.revision="${SETUP_ENVTEST_REF}"

# OS_PATCH_RUN changes on every publish (build-publish.yml passes the run id), so the upgrade
# layer is never served from the build cache and carries the Debian fixes of the build day.
ARG OS_PATCH_RUN=local
RUN echo "patching OS packages for run ${OS_PATCH_RUN}" \
    && apt-get update \
    && apt-get -y upgrade \
    && rm -rf /var/lib/apt/lists/*

COPY infra/tools/tools.lock infra/tools/install-tools.sh /tmp/tools/
RUN set -eux; \
    grep -P '^(helm|kubectl)\t' /tmp/tools/tools.lock > /tmp/tools/job.lock; \
    bash /tmp/tools/install-tools.sh /tmp/tools/job.lock /opt/tools linux/amd64; \
    rm -rf /tmp/tools; \
    /opt/tools/helm version --short; \
    /opt/tools/kubectl version --client

RUN set -eux; \
    GOBIN=/usr/local/bin go install "sigs.k8s.io/controller-runtime/tools/setup-envtest@${SETUP_ENVTEST_REF}"; \
    assets="$(setup-envtest use "${ENVTEST_K8S_VERSION}" --index "${ENVTEST_INDEX}" --bin-dir /opt/envtest -p path)"; \
    test "${assets}" = "/opt/envtest/k8s/${ENVTEST_K8S_VERSION}-linux-amd64"; \
    test -x "${assets}/kube-apiserver"; test -x "${assets}/etcd"; test -x "${assets}/kubectl"; \
    go clean -cache -modcache

ENV PATH=/opt/tools:${PATH} \
    KUBEBUILDER_ASSETS=/opt/envtest/k8s/${ENVTEST_K8S_VERSION}-linux-amd64 \
    ENVTEST_K8S_VERSION=${ENVTEST_K8S_VERSION}
