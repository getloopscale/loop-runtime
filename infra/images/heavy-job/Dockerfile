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
#     ENVTEST_ARCHIVE_SHA512 by infra/tools/install-envtest.sh, both read from
#     infra/kubernetes/version.conf as the envtest jobs in ci.yml read them. KUBEBUILDER_ASSETS
#     points at them, and /opt/envtest/k8s/VERSION names the version.
#
# Known CVEs of the upstream binaries are accepted one by one, for 30 days, in trivyignore.yaml.
#
# It runs as root: heavy-run mounts the job's caches under /root/.cache. Nothing in it is
# downloaded when a job runs.
FROM mirror.gcr.io/library/golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3

LABEL org.opencontainers.image.source="https://github.com/getloopscale/loop-runtime" \
      org.opencontainers.image.title="loopruntime-heavy-job" \
      org.opencontainers.image.description="Go test job image with pinned helm, kubectl and envtest"

# OS_PATCH_RUN changes on every publish (build-publish.yml passes the run id), so the upgrade
# layer is never served from the build cache and carries the Debian fixes of the build day.
ARG OS_PATCH_RUN=local
RUN echo "patching OS packages for run ${OS_PATCH_RUN}" \
    && apt-get update \
    && apt-get -y upgrade \
    && rm -rf /var/lib/apt/lists/*

COPY infra/tools/tools.lock infra/tools/install-tools.sh infra/tools/install-envtest.sh /tmp/tools/
COPY infra/kubernetes/version.conf /tmp/tools/kubernetes-version.conf
RUN set -eux; \
    . /tmp/tools/kubernetes-version.conf; \
    grep -P '^(helm|kubectl)\t' /tmp/tools/tools.lock > /tmp/tools/job.lock; \
    bash /tmp/tools/install-tools.sh /tmp/tools/job.lock /opt/tools linux/amd64; \
    assets=/opt/envtest/k8s/bin; \
    bash /tmp/tools/install-envtest.sh "${ENVTEST_K8S_VERSION}" "${ENVTEST_ARCHIVE_SHA512}" /tmp/tools/envtest.tar.gz "${assets}"; \
    test -x "${assets}/kube-apiserver"; test -x "${assets}/etcd"; test -x "${assets}/kubectl"; \
    echo "${ENVTEST_K8S_VERSION}" > /opt/envtest/k8s/VERSION; \
    rm -rf /tmp/tools; \
    /opt/tools/helm version --short; \
    /opt/tools/kubectl version --client

ENV PATH=/opt/tools:${PATH} \
    KUBEBUILDER_ASSETS=/opt/envtest/k8s/bin
