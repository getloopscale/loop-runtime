#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# capacity.sh <sha>: how many apps the platform installed on preprod holds. From a machine inside
# its VPC (getloopscale/infra-live, preprod-clusters.yml, action capacity), it runs
# infra/tests/livetest/platformcapacity: tenants signed up and apps deployed through the public
# API in steps, a sustained HTTP load on every app, and a stop at the first step that breaches an
# objective or a cap. The parameters are the LOOP_RUNTIME_CAPACITY_* variables of that package's
# config.go, each with a safe default.
#
# It leaves in $RUNNER_TEMP/capacity-evidence: capacity.json (every step and the capacity model),
# summary.md, ledger.json (what the run created, no credential), capacity.log, and in services/
# the logs since the run started of the deploy path (CAPACITY_LOG_SOURCES), redacted. It exits 0 when
# the run measured at least one step and deleted everything it created; a step that breaches an
# objective is the answer, not a failure.
#
# It takes go, kubectl and curl, KUBECONFIG with the contexts of the clusters, and no AWS
# secret: the tenants sign up as customers do, and their plan is written from a pod on core that
# reaches the database, as validate.sh does.
#
# The suite stops its ramp at LOOP_RUNTIME_CAPACITY_MAX_MINUTES (120 by default, 140 at most) and
# has 25 minutes to clean up. At 160 minutes it gets SIGTERM, ends what it does and still cleans
# up, and is killed 10 minutes later. The job and its credentials must outlast that.
set -euo pipefail

sha="${1:-}"
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || { echo "usage: $0 <sha of the installed commit>" >&2; exit 2; }
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECKOUT="$(cd "$HERE/../.." && pwd)"
# The addresses, the clusters and the database client of preprod, the ones validate uses.
# shellcheck source=SCRIPTDIR/../validate/environments/preprod.sh
source "$HERE/../validate/environments/preprod.sh"
SQL_POD=capacity-sql
EVIDENCE="${RUNNER_TEMP:?}/capacity-evidence"
WORK="$RUNNER_TEMP/capacity-work"
PORT_WAIT_SECONDS="${CAPACITY_PORT_WAIT_SECONDS:-30}"

log() { printf '%s preprod-capacity: %s\n' "$(date -u +%FT%TZ)" "$*" >&2; }

missing=()
for tool in go kubectl curl; do
  command -v "$tool" >/dev/null || missing+=("the command $tool")
done
[[ -n "${KUBECONFIG:-}" ]] || missing+=("KUBECONFIG")
(( ${#missing[@]} == 0 )) || { printf 'preprod capacity cannot run without %s\n' "${missing[@]}" >&2; exit 1; }

mkdir -p "$EVIDENCE" "$WORK"
chmod 700 "$WORK"
forwards=()
# shellcheck disable=SC2329 # the trap below calls it
finish() {
  local code=$?
  (( ${#forwards[@]} == 0 )) || kill "${forwards[@]}" 2>/dev/null || true
  kubectl --context core -n loop-runtime-system delete pod "$SQL_POD" --ignore-not-found --wait=false >/dev/null || code=1
  rm -rf "$WORK"
  exit "$code"
}
trap finish EXIT

# forward <port> <context> <namespace> <service> <remote port>: a port-forward that comes back
# when kubectl drops it, for as long as the run lasts.
forward() {
  local port=$1 context=$2 namespace=$3 service=$4 remote=$5
  ( while :; do kubectl --context "$context" -n "$namespace" port-forward "$service" "$port:$remote" >/dev/null 2>&1 || true; sleep 2; done ) &
  forwards+=($!)
}
free_port() { python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])' 2>/dev/null || echo $((20000 + RANDOM % 20000)); }
# ready <url>: the forwarded service answers within PORT_WAIT_SECONDS.
ready() {
  for _ in $(seq "$PORT_WAIT_SECONDS"); do
    curl -fsS -o /dev/null --max-time 5 "$1" 2>/dev/null && return 0
    sleep 1
  done
  return 1
}

sql_pod || { log "the pod $SQL_POD, which reaches the database, did not start"; exit 1; }

kratos_port=$(free_port)
forward "$kratos_port" core loop-runtime-auth svc/ory-kratos-admin 80
ready "http://127.0.0.1:$kratos_port/health/ready" || { log "Kratos's admin API does not answer through its port-forward"; exit 1; }
metrics_url=""
store_port=$(free_port)
read -r store_context store_namespace store_service store_remote <<<"$METRICS_STORE_FORWARD"
forward "$store_port" "$store_context" "$store_namespace" "$store_service" "$store_remote"
if ready "http://127.0.0.1:$store_port/-/ready"; then
  metrics_url="http://127.0.0.1:$store_port"
else
  log "the metrics store does not answer: the run reads every cluster from its API"
fi

suite="$WORK/platformcapacity.test"
(cd "$CHECKOUT/infra/tests" && GOWORK=off go test -c -tags=live -o "$suite" ./livetest/platformcapacity/)

export LOOP_RUNTIME_DOGFOOD_CLOUD_URL LOOP_RUNTIME_DOGFOOD_APP_URL LOOP_RUNTIME_DOGFOOD_AUTH_URL LOOP_RUNTIME_DOGFOOD_DEEP_HEALTH_URL
export LOOP_RUNTIME_DOGFOOD_KRATOS_ADMIN_URL="http://127.0.0.1:$kratos_port"
export LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT=core
export LOOP_RUNTIME_CAPACITY_CLUSTERS="$CLUSTER_CONTEXTS"
export LOOP_RUNTIME_CAPACITY_SQL_POD="$SQL_POD"
export LOOP_RUNTIME_CAPACITY_METRICS_URL="$metrics_url"
export LOOP_RUNTIME_CAPACITY_OUT="$EVIDENCE"
# In the tenants' addresses: a second run of one commit signs up addresses of its own.
LOOP_RUNTIME_CAPACITY_RUN_ID="${sha:0:7}-$(date -u +%m%d%H%M)"
export LOOP_RUNTIME_CAPACITY_RUN_ID
# The results name the commit they measured.
export LOOP_RUNTIME_CAPACITY_COMMIT="$sha"
# Steps per cell (LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL, "proof" for 50 to 160) multiply by the
# distinct cells among the clusters: a context named twice is one cell.
declare -A cell_contexts=()
for context in $CLUSTER_CONTEXTS; do [[ "$context" != cell-* ]] || cell_contexts[$context]=1; done
cells=${#cell_contexts[@]}
export LOOP_RUNTIME_CAPACITY_CELLS="${LOOP_RUNTIME_CAPACITY_CELLS:-$cells}"

# The deploy path a failed deploy goes through, as "<context> <namespace> <pod name prefix>":
# the API, which answers the 503s and 500s, the operators that provision a tenant and an app,
# and Argo CD, whose sync a release waits for. Without them a run's failures only had the
# API's answer, and the cause stayed in pods restarted soon after (#970).
CAPACITY_LOG_SOURCES=(
  "core loop-runtime-system loop-runtime-api"
  "core loop-runtime-system loop-runtime-tenant-operator"
  "core loop-runtime-system loop-runtime-app-operator"
  "core argocd argocd-application-controller"
  "core argocd argocd-repo-server"
  "core argocd argocd-server"
)

# keep_service_logs <since>: the logs of CAPACITY_LOG_SOURCES since <since>, one file per pod in
# $EVIDENCE/services, redacted as validate.sh redacts its own (infra/validate/redact.py). A log
# that cannot be read is named and does not change the result; logs that cannot be redacted
# are removed.
keep_service_logs() {
  local since=$1 dir="$EVIDENCE/services" context namespace prefix pod file
  (umask 077; mkdir -p "$dir")
  while read -r context namespace prefix; do
    while read -r pod; do
      [[ -n "$pod" && "$pod" == "$prefix"* ]] || continue
      (umask 077; kubectl --context "$context" --request-timeout=60s -n "$namespace" logs "pod/$pod" --all-containers --prefix \
        --timestamps --since-time="$since" </dev/null >"$dir/$context.$namespace.$pod.log" 2>&1) ||
        log "the logs of $pod in $namespace on $context could not be read"
    done < <(kubectl --context "$context" --request-timeout=60s -n "$namespace" get pods \
      -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' </dev/null 2>/dev/null)
  done < <(printf '%s\n' "${CAPACITY_LOG_SOURCES[@]}")
  local -a kept=()
  while read -r file; do kept+=("$file"); done < <(cd "$dir" && find . -type f -name '*.log' | sed 's|^\./||')
  if (( ${#kept[@]} > 0 )) && ! python3 -I "$CHECKOUT/infra/validate/redact.py" --from "$dir" --to "$dir" -- "${kept[@]}"; then
    rm -rf "$dir"
    log "the logs of the deploy path could not be redacted, and were removed"
  fi
}

log "measuring the capacity of ${sha:0:7}"
started=$(date -u +%FT%TZ)
code=0
# The suite's own directory, as go test runs it: GrantEarlyAccess finds infra/staging from there.
(cd "$CHECKOUT/infra/tests/livetest/platformcapacity" &&
  timeout --kill-after=10m 160m "$suite" -test.v -test.count=1 -test.timeout=0 -test.run '^TestPlatformCapacityLive$') \
  2>&1 | tee "$EVIDENCE/capacity.log" || code=$?
keep_service_logs "$started"
[[ ! -f "$EVIDENCE/summary.md" ]] || cat "$EVIDENCE/summary.md"
(( code == 0 )) || log "the capacity run of ${sha:0:7} failed (exit $code); see capacity.log in the evidence"
exit "$code"
