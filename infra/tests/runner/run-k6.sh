#!/usr/bin/env bash
# Runs one k6 script as a Job in the core cluster of a dev or staging environment.
#
# Usage:
#   run-k6.sh <script> [tenants]
#
# Example:
#   K6_KUBE_CONTEXT=core run-k6.sh scripts/l1-10-tenants.js 2
#
# Steps:
#   1. The safety guard refuses a production context.
#   2. Packs the app the tests deploy (the env-probe fixture) into
#      fixtures/bundle.tar.gz and builds a k6 archive of the script, which
#      carries its imports and that bundle.
#   3. Replaces the k6-suite ConfigMap and the k6-runner Job, follows the logs
#      and exits with the Job's result: 0 when k6 passed every threshold and the
#      teardown deleted every tenant it created.
#
# Needs kubectl, envsubst and k6 (the same 0.52 the Job runs; K6_BIN overrides).
#
# Settings, all optional:
#   K6_KUBE_CONTEXT              kubectl context (default: the current one)
#   K6_NAMESPACE                 where the Job runs (default: loop-runtime-system)
#   K6_DOMAIN                    the environment's public domain
#                                (default: staging.getloopscale.com)
#   K6_API_URL, K6_AUTH_URL, K6_CLOUD_URL, K6_APP_URL
#                                override the URLs derived from K6_DOMAIN
#   K6_PROMETHEUS_RW_SERVER_URL  remote write endpoint (default: the metrics store
#                                in the monitoring namespace)
#   K6_DURATION, K6_SANDBOX_RATE, K6_RAG_RATE
#                                load settings of the sandbox and RAG scripts
#   K6_RUN_ID                    names the run's accounts and its testid label
#   K6_SUITE_CONFIGMAP           the ConfigMap that holds the archive (default: k6-suite)
#   K6_ARCHIVE_ONLY=1            stop after writing the ConfigMap; the k6-operator
#                                TestRuns and the soak CronJob run it themselves

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
K6_DIR="$(cd "$SCRIPT_DIR/../performance/k6" && pwd)"
FIXTURE_DIR="$(cd "$SCRIPT_DIR/../livetest/dogfood/fixtures/env-probe" && pwd)"

if [[ $# -lt 1 ]]; then
  echo "usage: run-k6.sh <script> [tenants]" >&2
  exit 64
fi
K6_SCRIPT="$1"
K6_TENANTS="${2:-}"
if [[ ! -f "$K6_DIR/$K6_SCRIPT" ]]; then
  echo "run-k6.sh: no script at $K6_DIR/$K6_SCRIPT" >&2
  exit 64
fi

if [[ -n "${K6_KUBE_CONTEXT:-}" ]]; then
  kubectl config use-context "$K6_KUBE_CONTEXT" >/dev/null
fi
# shellcheck source=./safety.sh
. "$SCRIPT_DIR/safety.sh"
loop_runtime_safety_check

K6_BIN="${K6_BIN:-k6}"
K6_NAMESPACE="${K6_NAMESPACE:-loop-runtime-system}"
K6_DOMAIN="${K6_DOMAIN:-staging.getloopscale.com}"
K6_AUTH_URL="${K6_AUTH_URL:-https://auth.$K6_DOMAIN}"
K6_CLOUD_URL="${K6_CLOUD_URL:-https://cloud.$K6_DOMAIN}"
K6_APP_URL="${K6_APP_URL:-https://app.$K6_DOMAIN}"
K6_API_URL="${K6_API_URL:-$K6_APP_URL/engine}"
K6_PROMETHEUS_RW_SERVER_URL="${K6_PROMETHEUS_RW_SERVER_URL:-http://metrics-store.monitoring.svc.cluster.local:9090/api/v1/write}"
K6_RUN_ID="${K6_RUN_ID:-$(date -u +%m%d%H%M)}"
K6_SUITE_CONFIGMAP="${K6_SUITE_CONFIGMAP:-k6-suite}"
JOB_NAME="k6-runner"

echo "k6 runner"
echo "  script:    $K6_SCRIPT"
echo "  tenants:   ${K6_TENANTS:-as the script sets}"
echo "  run id:    $K6_RUN_ID"
echo "  api:       $K6_API_URL"
echo "  namespace: $K6_NAMESPACE"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

echo "[1/4] packing the app bundle and the k6 archive"
tar --sort=name --owner=0 --group=0 --numeric-owner --mtime=@0 \
  -czf "$K6_DIR/fixtures/bundle.tar.gz" -C "$FIXTURE_DIR" .
cp "$FIXTURE_DIR/.loopzero/services.json" "$K6_DIR/fixtures/services.json"
# k6 evaluates the script's options here, not in the Job, so the settings that shape
# the load go into the archive.
settings=()
for name in K6_TENANTS K6_DURATION K6_SANDBOX_RATE K6_RAG_RATE; do
  if [[ -n "${!name:-}" ]]; then
    settings+=(-e "$name=${!name}")
  fi
done
(cd "$K6_DIR" && "$K6_BIN" archive --quiet "${settings[@]}" -O "$work/archive.tar" "$K6_SCRIPT")

echo "[2/4] writing the archive to the ConfigMap $K6_SUITE_CONFIGMAP"
kubectl -n "$K6_NAMESPACE" create configmap "$K6_SUITE_CONFIGMAP" \
  --from-file=archive.tar="$work/archive.tar" \
  --dry-run=client -o yaml | kubectl apply --server-side --force-conflicts -f -
if [[ "${K6_ARCHIVE_ONLY:-}" == "1" ]]; then
  exit 0
fi
kubectl -n "$K6_NAMESPACE" delete job "$JOB_NAME" --ignore-not-found --wait=true

echo "[3/4] starting the Job"
export K6_SUITE_CONFIGMAP K6_NAMESPACE K6_RUN_ID K6_TENANTS K6_API_URL K6_AUTH_URL K6_CLOUD_URL K6_APP_URL K6_PROMETHEUS_RW_SERVER_URL
# Only these names are substituted, so a literal $ elsewhere in the template stays.
# shellcheck disable=SC2016 # the list names variables for envsubst, not the shell
envsubst '${K6_SUITE_CONFIGMAP} ${K6_NAMESPACE} ${K6_RUN_ID} ${K6_TENANTS} ${K6_API_URL} ${K6_AUTH_URL} ${K6_CLOUD_URL} ${K6_APP_URL} ${K6_PROMETHEUS_RW_SERVER_URL}' \
  < "$K6_DIR/job-template.yaml" | kubectl apply -f -

echo "[4/4] following the logs"
kubectl -n "$K6_NAMESPACE" wait --for=condition=Ready pod \
  -l app.kubernetes.io/name=k6-runner --timeout=180s >/dev/null || true
kubectl -n "$K6_NAMESPACE" logs -f "job/$JOB_NAME" -c k6 || true

# The log stream can end before the Job records its result.
for _ in $(seq 1 60); do
  conditions="$(kubectl -n "$K6_NAMESPACE" get job "$JOB_NAME" --ignore-not-found \
    -o jsonpath='{.metadata.name}{range .status.conditions[*]} {.type}={.status}{end}')"
  case "$conditions" in
    "")
      echo "k6 run $K6_RUN_ID was stopped: its Job was deleted" >&2
      exit 1
      ;;
    *" Complete=True"*)
      echo "k6 run $K6_RUN_ID passed"
      exit 0
      ;;
    *" Failed=True"*)
      echo "k6 run $K6_RUN_ID failed; the logs above say which threshold or call" >&2
      exit 1
      ;;
  esac
  sleep 5
done
echo "k6 run $K6_RUN_ID: the Job has no result after the logs ended" >&2
exit 2
