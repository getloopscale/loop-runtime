#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# install.sh openbao
# install.sh platform
#
# Installs loop-runtime on the clusters of preprod, from nothing to every Deployment ready. It is
# what `task staging:platform` is to staging, without what staging needs for the AWS emulator.
#
#   openbao    first: OpenBao on the secrets cluster, not initialised. openbao-init.sh does
#              that next, once per stack, on its own and with other credentials.
#   platform   everything else. Refuses, before it changes anything, while OpenBao is not
#              initialised and unsealed.
#
# getloopscale/infra-live's preprod-clusters.yml runs it on the runner inside the VPC, since the
# clusters' API is private, with the outputs of the stack as the variables sync.sh names. Needs
# aws, kubectl, helm, helmfile, cosign, curl, go, jq, yq (mikefarah's v4), openssl and python3, and AWS
# credentials that may read and write the secrets under loop-runtime/preprod/.
#
# `platform` is idempotent: run it again after a failure. Secrets and keys that exist are kept.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

CRDS="https://raw.githubusercontent.com/prometheus-operator/prometheus-operator/v0.96.0/example/prometheus-operator-crd"
# The ServiceMonitor, PodMonitor and PrometheusRule kinds the charts create objects of.
MONITORING_CRDS="$CRDS/monitoring.coreos.com_servicemonitors.yaml $CRDS/monitoring.coreos.com_prometheusrules.yaml $CRDS/monitoring.coreos.com_podmonitors.yaml"
export MONITORING_CRDS
PLATFORM_SECRET=loop-runtime/preprod/platform
# {"data-plane-openai-api-key": "..."}: keys a third party issues. Kept apart from the platform
# secret, which goes with the stack.
ISSUED_KEYS_SECRET=loop-runtime/preprod/platform-issued-keys
READY_ATTEMPTS="${INSTALL_READY_ATTEMPTS:-24}"
READY_PAUSE_SECONDS="${INSTALL_READY_PAUSE_SECONDS:-5}"
usage="usage: $0 <openbao|platform>"
phase="${1:?$usage}"
case "$phase" in
  openbao) clusters=(secrets) ;;
  platform) clusters=(core build cell-0 cell-1 secrets) ;;
  *) echo "$usage" >&2; exit 2 ;;
esac

log() { printf 'preprod-install: %s\n' "$*" >&2; }
scripts=infra/helmfile/scripts

# Every tool, checked before any cluster is touched: a missing one used to show only at the step
# that needed it, a whole install later (#645).
missing=()
for tool in aws kubectl helm helmfile cosign curl go jq yq openssl python3; do
  command -v "$tool" >/dev/null || missing+=("$tool")
done
if ((${#missing[@]})); then
  log "missing tools: ${missing[*]}"
  exit 1
fi

KUBECONFIG="$(mktemp)" # mode 0600
export KUBECONFIG
issued="$(mktemp)"
trap 'rm -f "$KUBECONFIG" "$issued"' EXIT
# Credentials, the clusters' APIs, the CRDs and every chart, before the first change: a chart
# repository that did not answer used to stop the install inside a sync (#644). It writes the
# kubeconfig's contexts.
bash infra/preprod/preflight.sh "$phase"

monitoring_crds() {
  local cluster url files=()
  for url in $MONITORING_CRDS; do
    files+=(-f "$url")
  done
  for cluster in "$@"; do
    kubectl --context "$cluster" create namespace monitoring --dry-run=client -o yaml | kubectl --context "$cluster" apply -f - >/dev/null
    kubectl --context "$cluster" apply --server-side "${files[@]}" >/dev/null
  done
}

if [[ "$phase" == openbao ]]; then
  monitoring_crds secrets
  bash infra/preprod/sync.sh secrets
  log "OpenBao is installed; openbao-init.sh comes next, unless it has run on this stack"
  exit 0
fi

bash infra/preprod/openbao-ready.sh
log "secrets the platform makes for itself"
bash "$scripts/seed-aws-platform-secret.sh" "$PLATFORM_SECRET"
# Standard error is kept, to tell a secret that does not exist from one that cannot be read.
if failure="$({ aws secretsmanager get-secret-value --secret-id "$ISSUED_KEYS_SECRET" --query SecretString --output text >"$issued"; } 2>&1)"; then
  PLATFORM_ISSUED_KEYS_FILE="$issued" bash infra/staging/platform-issued-keys.sh "$PLATFORM_SECRET"
elif [[ "$failure" == *ResourceNotFoundException* ]]; then
  log "no $ISSUED_KEYS_SECRET: the keys a third party issues keep their placeholders"
else
  log "cannot read $ISSUED_KEYS_SECRET: $failure"
  exit 1
fi
bash "$scripts/seed-aws-cosign-key.sh" loop-runtime/preprod/cosign-signing-key
# The public halves of the keys loop-console and the MCP server sign with.
public_keys="$(aws secretsmanager get-secret-value --secret-id "$PLATFORM_SECRET" --query SecretString --output text |
  jq -ec '[."service-auth-ed25519-public-key", ."service-auth-mcp-ed25519-public-key"] | select(all)')" ||
  { log "$PLATFORM_SECRET holds no service-auth public keys"; exit 1; }
LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY="$(jq -r '.[0]' <<<"$public_keys")"
LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY="$(jq -r '.[1]' <<<"$public_keys")"
export LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY

log "what the charts expect in the clusters"
bash "$scripts/bootstrap-aws-clusters.sh" pre-core
monitoring_crds "${clusters[@]}"

bash infra/preprod/sync.sh secrets
bash infra/preprod/openbao-ready.sh
bash infra/preprod/sync.sh platform
bash "$scripts/bootstrap-aws-clusters.sh" post-core

# The API exits at boot while no ClusterCredential is connected: the pod that started before
# post-core is replaced rather than waited for. The stamp has nanoseconds because
# `kubectl rollout restart` refuses a second restart in the same second.
kubectl --context core -n loop-runtime-system patch deployment/loop-runtime-api --type merge \
  -p "{\"spec\":{\"template\":{\"metadata\":{\"annotations\":{\"kubectl.kubernetes.io/restartedAt\":\"$(date -u +%Y-%m-%dT%H:%M:%S.%NZ)\"}}}}}" >/dev/null
kubectl --context core -n loop-runtime-system rollout status deployment/loop-runtime-api --timeout=10m
# Its readiness also covers Argo CD and Gitea, whose credentials post-core has just written.
for (( attempt = 1; ; attempt++ )); do
  kubectl --context core -n loop-runtime-system exec deploy/loop-runtime-api -- \
    wget -qO- http://127.0.0.1:3001/api/v1/health/ready && break
  (( attempt < READY_ATTEMPTS )) || { log "loop-runtime-api is not ready"; exit 1; }
  sleep "$READY_PAUSE_SECONDS"
done

# Both seeds restart what reads them and wait, so they come after the API is ready.
bash "$scripts/bootstrap-aws-clusters.sh" broker-tokens
bash "$scripts/bootstrap-aws-clusters.sh" data-plane-keys
bash infra/staging/rollout-check.sh "${clusters[@]}"
log "installed"
