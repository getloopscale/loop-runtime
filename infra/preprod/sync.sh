#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# sync.sh <secrets|platform|core|build|cell-0|cell-1|middlewares>
#
# The helmfile syncs of the preprod environment, in the order its clusters need each other.
# Two load balancers exist only after the sync that creates their Ingress, and other
# clusters read their names:
#
#   metrics store  on core; the agents of build, the cells and secrets write to it
#   Loki           on build; Promtail of core, the cells and secrets pushes to it, and
#                  loop-runtime-api reads it
#
#   secrets    OpenBao on the secrets cluster, and its certificate. openbao-init.sh comes after
#              it, once per stack: it initialises the vault, runs the openbao-init release and gives
#              loop-runtime-api its AppRole on core.
#   platform   core, build, the cells, then core's Promtail, API, Grafana and loop-edge again, and last
#              the secrets cluster's snapshot agent, Promtail and Prometheus agent, which
#              carry OpenBao's audit trail. Ends with network-check.sh. Refuses without both halves of the AppRole.
#
# The core and middlewares stages, which upgrade loop-runtime-api, first check the clone runner
# the build sync would select (infra/helmfile/scripts/clone-runner-check.sh), then sync the
# clone templates alone and prove them installed (clone-runner-installed-check.sh), and stop
# before the API moves when either fails.
#
# The platform phase is also five stages a pipeline can run one at a time and retry alone:
# `core`, `build`, `cell-0`, `cell-1` and `middlewares` (the second core sync, the secrets
# cluster's agents, the Traefik middlewares and network-check.sh). A stage reads the load
# balancer names it needs from LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME and
# LOOP_RUNTIME_LOKI_ALB_DNS_NAME, and finds them in the clusters when they are not set. `core`
# and `build` write the name their sync creates to $INSTALL_OUTPUTS_FILE, when it is set, as
# KEY=value.
#
# Before `platform`: infra/helmfile/scripts/seed-aws-platform-secret.sh,
# seed-aws-cosign-key.sh and `bootstrap-aws-clusters.sh pre-core`, and the Prometheus Operator
# CRDs on every cluster. After it: the other phases of bootstrap-aws-clusters.sh.
#
# The variables infra/helmfile/environments/preprod.yaml lists come from the caller, except
# the two load balancer names and the cell, which this script sets. Contexts, one kubeconfig:
# core, build, cell-0, cell-1, secrets. Idempotent: run it again after a failure.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

usage="usage: $0 <secrets|platform|core|build|cell-0|cell-1|middlewares>"
phase="${1:?$usage}"
export LOOP_RUNTIME_CORE_CONTEXT=core LOOP_RUNTIME_BUILD_CONTEXT=build
cells=(cell-0 cell-1)

# helmfile caches a pulled chart under its name and version, not its digest, and reuses it
# without asking the registry, so a chart cached earlier would skip the digest every release
# pins (#664). Each run pulls into a cache of its own.
HELMFILE_CACHE_HOME="$(mktemp -d)"
export HELMFILE_CACHE_HOME
trap 'rm -rf "$HELMFILE_CACHE_HOME"' EXIT

log() { printf 'preprod-sync: %s\n' "$*" >&2; }

# require <variable>...: every missing one is named at once.
require() {
  local name missing=()
  for name in "$@"; do
    [[ -n "${!name:-}" ]] || missing+=("$name")
  done
  if (( ${#missing[@]} > 0 )); then
    log "not set: ${missing[*]} (infra/helmfile/environments/preprod.yaml says where each comes from)"
    exit 1
  fi
}

# dependency_repositories: adds to Helm every repository a local chart's dependency names by
# address. helmfile runs `helm dependency build` on a local chart before it syncs, and Helm finds
# the repository by that address among the ones it knows; the runner starts with none, so the
# core sync stopped on velero with "no repository definition" (#752). The name is made from the
# address, which is what Helm matches. yq separates the files with ---, which grep drops.
dependency_repositories() {
  local url
  while read -r url; do
    [[ -n "$url" ]] || continue
    bash infra/staging/retry.sh helm repo add "deps-$(tr -c 'a-zA-Z0-9\n' '-' <<<"${url#*://}")" "$url" --force-update >/dev/null
  done < <(yq -r '.dependencies[]?.repository | select(test("^https?://"))' infra/helm/*/Chart.yaml charts/*/Chart.yaml \
    | grep -E '^https?://' | sort -u)
}

# sync <core|build|cell|secrets> [helmfile arguments]
sync() {
  local file="$1"
  shift
  log "sync $file ${LOOP_RUNTIME_CELL_CONTEXT:-} $*"
  bash infra/staging/retry.sh helmfile -f "infra/helmfile/$file.helmfile.yaml.gotmpl" -e preprod "$@" sync
}

# address <loki|metrics-store>: exports the name of a load balancer the last sync created.
address() {
  local assignment
  assignment="$(bash infra/staging/monitoring-addresses.sh "$1" --wait 600)"
  eval "$assignment"
}

# known <loki|metrics-store>: the name from the environment, or from the clusters when unset.
known() {
  case "$1" in
    loki) [[ -n "${LOOP_RUNTIME_LOKI_ALB_DNS_NAME:-}" ]] || address loki ;;
    metrics-store) [[ -n "${LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME:-}" ]] || address metrics-store ;;
  esac
}

# output <variable>: hands a value a later stage reads to $INSTALL_OUTPUTS_FILE.
output() {
  [[ -n "${INSTALL_OUTPUTS_FILE:-}" ]] || return 0
  printf '%s=%s\n' "$1" "${!1}" >>"$INSTALL_OUTPUTS_FILE"
}

require_platform() {
  require LOOP_RUNTIME_DB_HOST LOOP_RUNTIME_DB_PORT LOOP_RUNTIME_DB_NAME LOOP_RUNTIME_DB_MASTER_SECRET \
    LOOP_RUNTIME_CACHE_HOST LOOP_RUNTIME_CACHE_PORT LOOP_RUNTIME_CACHE_AUTH_SECRET LOOP_RUNTIME_VPC_ID \
    LOOP_RUNTIME_EDGE_KVS_ARN LOOP_RUNTIME_CONSOLE_CERTIFICATE_ARN LOOP_RUNTIME_ORIGIN_CERTIFICATE_ARN \
    LOOP_RUNTIME_CORE_API_INTERNAL_CERTIFICATE_ARN LOOP_RUNTIME_CORE_API_INTERNAL_URL LOOP_RUNTIME_CELL_ORIGINS \
    LOOP_RUNTIME_GITHUB_APP_SLUG LOOP_RUNTIME_GITHUB_APP_CLIENT_ID LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY \
    LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY OPENBAO_AWS_KMS_KEY_ID LOOP_RUNTIME_AUTOSCALING \
    LOOP_RUNTIME_REGISTRY_ENDPOINT_ADDRESSES
  local halves
  halves="$(kubectl --context core -n loop-runtime-system get secret loop-runtime-openbao-approle \
    -o 'go-template={{if .data.OPENBAO_VAULT_ROLE_ID}}role {{end}}{{if .data.OPENBAO_VAULT_SECRET_ID}}secret{{end}}' 2>/dev/null || true)"
  if [[ "$halves" != "role secret" ]]; then
    log "core's loop-runtime-system/loop-runtime-openbao-approle holds '$halves', not both halves of the AppRole: run '$0 secrets' and infra/preprod/openbao-init.sh first"
    exit 1
  fi
}

# templates_before_api: every sync that moves loop-runtime-api runs it first. The clone
# runner the build sync would select must unpack the sources the API publishes; then, on a
# build cluster that has a build release, the clone templates are synced alone and proved
# installed (release deployed, pinned runner, the chart's clone step), so the API never runs
# ahead of templates that cannot open its sources. The build identities, the Argo controller,
# whose defaults give the executor its own ServiceAccount, the build pool's seccomp profiles and
# its NodePool go with them: the API submits workflows that need all of them (#1376). A template
# that did not install stops the stage, and this script, before the API moves.
templates_before_api() {
  bash infra/helmfile/scripts/clone-runner-check.sh build infra/helmfile/environments/preprod.yaml
  # In a subshell: the address read for this sync is not handed to the stage, which reads
  # it from the clusters it syncs.
  if [[ "$(bash infra/helmfile/scripts/build-release-present.sh build)" == yes ]]; then
    (
      unset LOOP_RUNTIME_CELL_CONTEXT
      known metrics-store
      sync build --selector name=build-identities --selector name=argo-workflows --selector name=build-node-profiles --selector name=karpenter-nodes --selector name=loop-runtime-build-cwts
    )
  fi
  bash infra/helmfile/scripts/clone-runner-installed-check.sh --before-api build infra/helmfile/environments/preprod.yaml
}

stage_core() {
  unset LOOP_RUNTIME_CELL_CONTEXT
  templates_before_api
  # The cells' Traefik CRDs before the API that renders body caps with disableResponseBuffer,
  # which an older CRD drops without an error (#678).
  bash infra/staging/traefik-crds.sh "${cells[@]}"
  # The cells' rate limit before their Traefik: the websecure entry point puts it in front of
  # every route, and a missing middleware disables them all (#1324).
  bash infra/staging/cell-middlewares.sh infra/helmfile/environments/preprod.yaml "${cells[@]}"
  sync core --selector 'name!=promtail,name!=loop-edge'
  address metrics-store
  output LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME
}

stage_build() {
  unset LOOP_RUNTIME_CELL_CONTEXT
  known metrics-store
  sync build
  # The clone templates the build sync installed are the ones the API needs.
  bash infra/helmfile/scripts/clone-runner-installed-check.sh build infra/helmfile/environments/preprod.yaml
  address loki
  output LOOP_RUNTIME_LOKI_ALB_DNS_NAME
}

# stage_cell <cell-N>
stage_cell() {
  known metrics-store
  known loki
  # The cell verifies tenant images against the key the build sync wrote.
  bash infra/staging/tenant-signing-pubkey.sh "$1"
  LOOP_RUNTIME_CELL_CONTEXT="$1" sync cell
}

stage_middlewares() {
  unset LOOP_RUNTIME_CELL_CONTEXT
  known metrics-store
  known loki
  templates_before_api
  sync core --selector name=promtail --selector name=loop-runtime-api --selector name=grafana --selector name=loop-edge
  sync secrets --kube-context secrets --selector name=openbao-snapshot-agent --selector name=promtail --selector name=prometheus-agent
  # Traefik disables a route whose middleware does not exist, and these are in no release.
  local cluster
  for cluster in core "${cells[@]}"; do
    bash infra/helm/traefik/render-middlewares.sh infra/helmfile/environments/preprod.yaml | kubectl --context "$cluster" apply -f -
  done
  bash infra/preprod/network-check.sh
}

dependency_repositories

case "$phase" in
  secrets)
    require OPENBAO_AWS_KMS_KEY_ID LOOP_RUNTIME_AUTOSCALING
    # The helmfile names the local context; --kube-context replaces it. Karpenter first: what does
    # not fit on the node group waits for the nodes it starts.
    sync secrets --kube-context secrets --selector name=platform-priority-class --selector name=karpenter-crd \
      --selector name=karpenter --selector name=karpenter-nodes --selector name=cert-manager --selector name=cluster-issuer \
      --selector name=openbao-cert --selector name=openbao
    ;;
  platform)
    require_platform
    # The whole phase reads every name from the clusters it has just synced.
    unset LOOP_RUNTIME_LOKI_ALB_DNS_NAME LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME
    stage_core
    stage_build
    for cell in "${cells[@]}"; do
      stage_cell "$cell"
    done
    stage_middlewares
    ;;
  core | build | middlewares)
    require_platform
    "stage_$phase"
    ;;
  cell-0 | cell-1)
    require_platform
    stage_cell "$phase"
    ;;
  *)
    echo "$usage" >&2
    exit 2
    ;;
esac
log "$phase done"
