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
#   - the envtest binaries of ENVTEST_K8S_VERSION, from the release archive checked against
#     ENVTEST_ARCHIVE_SHA512 by infra/tools/install-envtest.sh, as the envtest jobs
#     in ci.yml installs them. KUBEBUILDER_ASSETS points at them;
#   - what CI's test jobs have besides Go, so a suite that is green in CI is green here: the
#     hosted runner's jq, yq, node, python3 with PyYAML, unzip and the docker client, helmfile at
#     the version tools.lock pins, and task, trufflehog and promtool from infra/tools/test-tools.lock,
#     the file the CI jobs install them from. On 2026-12-26, 254 tests of infra/tests/unit failed
#     here on develop for want of them alone. jq and yq come from tools.lock, the Debian packages
#     carry the rest. The docker client finds a daemon only where heavy-run gives the job one;
#   - /work, where heavy-run mounts the job's tree, in the system gitconfig as a safe directory:
#     the tree belongs to whoever synced it and the job runs as root, so git refuses it as of
#     dubious ownership, and a safe.directory in $HOME is gone once a test changes HOME.
#
# The envtest values must match the envtest-cache job's env in .github/workflows/ci.yml;
# the heavy-job-image job there fails when they drift apart.
#
# Known CVEs of the upstream binaries are accepted one by one, for 30 days, in trivyignore.yaml.
#
# It runs as root: heavy-run mounts the job's caches under /root/.cache. Nothing in it is
# downloaded when a job runs.
FROM mirror.gcr.io/library/golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3

ARG ENVTEST_K8S_VERSION=1.34.1
# The SHA-512 of envtest-v1.34.1-linux-amd64.tar.gz in the envtest index at the controller-tools
# commit that published 1.34.1.
ARG ENVTEST_ARCHIVE_SHA512=c5e7c237ae18a8c65d0df1214b864ecd19aa9ff4f1383dbd477c202546d778c0f74efe15750ec38f57d8de26ba17cd62f404446cdd3c975399a5d4589de35cdd

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime" \
      org.opencontainers.image.title="loopruntime-heavy-job" \
      org.opencontainers.image.description="Go test job image with pinned helm, kubectl and envtest ${ENVTEST_K8S_VERSION}" \
      io.loop-runtime.envtest.version="${ENVTEST_K8S_VERSION}" \
      io.loop-runtime.envtest.sha512="${ENVTEST_ARCHIVE_SHA512}"

# OS_PATCH_RUN changes on every publish (build-publish.yml passes the run id), so the upgrade
# layer is never served from the build cache and carries the Debian fixes of the build day.
ARG OS_PATCH_RUN=local
RUN echo "patching OS packages for run ${OS_PATCH_RUN}" \
    && apt-get update \
    && apt-get -y upgrade \
    && apt-get install -y --no-install-recommends python3 python3-yaml unzip nodejs docker-cli \
    && rm -rf /var/lib/apt/lists/* \
    && git config --system --add safe.directory /work

COPY infra/tools/tools.lock infra/tools/test-tools.lock infra/tools/install-tools.sh infra/tools/install-envtest.sh /tmp/tools/
RUN set -eux; \
    # cosign and oras install the source builds (OCI artifacts), and stay out of the image.
    grep -P '^(cosign|oras)\t' /tmp/tools/tools.lock > /tmp/tools/oci.lock; \
    bash /tmp/tools/install-tools.sh /tmp/tools/oci.lock /tmp/tools/oci-bin linux/amd64; \
    export PATH="/tmp/tools/oci-bin:${PATH}"; \
    grep -P '^(helm|kubectl|helmfile|jq|yq)\t' /tmp/tools/tools.lock > /tmp/tools/job.lock; \
    bash /tmp/tools/install-tools.sh /tmp/tools/job.lock /opt/tools linux/amd64; \
    bash /tmp/tools/install-tools.sh /tmp/tools/test-tools.lock /opt/test-tools linux/amd64; \
    assets="/opt/envtest/k8s/${ENVTEST_K8S_VERSION}-linux-amd64"; \
    bash /tmp/tools/install-envtest.sh "${ENVTEST_K8S_VERSION}" "${ENVTEST_ARCHIVE_SHA512}" /tmp/tools/envtest.tar.gz "${assets}"; \
    test -x "${assets}/kube-apiserver"; test -x "${assets}/etcd"; test -x "${assets}/kubectl"; \
    rm -rf /tmp/tools; \
    /opt/tools/helm version --short; \
    /opt/tools/kubectl version --client; \
    /opt/tools/helmfile --version; \
    /opt/test-tools/task --version

ENV PATH=/opt/tools:/opt/test-tools:${PATH} \
    KUBEBUILDER_ASSETS=/opt/envtest/k8s/${ENVTEST_K8S_VERSION}-linux-amd64 \
    ENVTEST_K8S_VERSION=${ENVTEST_K8S_VERSION}
