#!/usr/bin/env bash
# admin-evict-tenants — bulk cleanup of load-test tenants.
#
# Replaces the kubectl workarounds used iteratively in the L3 v1-v7 load runs.
# Idempotent, handles finalizers, safe to re-run.
#
# The Kubernetes steps are best-effort: a resource that is already gone is not
# an error. The database step is authoritative: it is the API's eviction, one
# transaction, and a failure there fails the whole run.
#
# Usage:
#   tools/admin-evict-tenants.sh --pattern 'tn-lt-%'          # default: load-test tenants
#   tools/admin-evict-tenants.sh --pattern 'tn-lt-l3-%'       # only the L3 tenants
#
# Plan: 50k-immediate-focus (T-02)
set -euo pipefail

PATTERN="${PATTERN:-tn-lt-%}"
CTX_MGMT="${CTX_MGMT:-do-sfo3-loop-runtime-infra-dev-sfo3-mgmt}"
CTX_RUNTIME="${CTX_RUNTIME:-do-sfo3-loop-runtime-infra-dev-sfo3-runtime}"
CTX_BUILD="${CTX_BUILD:-do-sfo3-loop-runtime-infra-dev-sfo3-build}"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --pattern) PATTERN="$2"; shift 2 ;;
    -h|--help)
      echo "Usage: $0 [--pattern 'tn-<prefix>%']"
      echo "Env: CTX_MGMT, CTX_RUNTIME, CTX_BUILD (default: dev clusters), API_URL (in-cluster API)"
      exit 0
      ;;
    *) echo "Unknown arg: $1" >&2; exit 1 ;;
  esac
done

if [ "$PATTERN" = "%" ] || [ "$PATTERN" = "tn-%" ]; then
  echo "ERROR: pattern '$PATTERN' matches every tenant; the API eviction refuses it. Name a narrower prefix." >&2
  exit 1
elif ! [[ "$PATTERN" =~ ^tn-[a-z0-9-]*%$ ]]; then
  echo "ERROR: --pattern must be a tenant-id prefix followed by % (e.g. 'tn-lt-%'), got '$PATTERN'" >&2
  exit 1
fi

echo "=== admin-evict-tenants ==="
echo "pattern: $PATTERN"
echo "mgmt:    $CTX_MGMT"
echo "runtime: $CTX_RUNTIME"
echo "build:   $CTX_BUILD"
echo ""

# Translate SQL LIKE pattern → K8s resource name prefix (tn-lt-% → tn-lt-)
RES_PREFIX="${PATTERN%%\%*}"

# ---- Step 1: stop load-test processes that would recreate tenants (none running is fine) ----
pkill -9 -f "real_deploy_test\|go test ./infra/tests/performance/load" 2>/dev/null || true
sleep 2

# ---- Step 2: Clean argo workflows that may recreate tenants ----
echo "[1/6] Deleting argo workflows..."
kubectl --context="$CTX_BUILD" -n argo delete wf --all \
  --grace-period=0 --force --wait=false 2>&1 | tail -2 || true

# ---- Step 3: Delete tenant CRs (triggers operator deletionTimestamp) ----
echo "[2/6] Deleting L3/loadtest CRs (finalizers may block)..."
for CRD in tenants environments loopruntimeapplications exposedroutes; do
  COUNT=$(kubectl --context="$CTX_MGMT" -n loop-runtime-system get "$CRD" --no-headers 2>/dev/null | grep -c "$RES_PREFIX" || true)
  if [ "$COUNT" -gt 0 ]; then
    echo "  $CRD: deleting $COUNT"
    kubectl --context="$CTX_MGMT" -n loop-runtime-system get "$CRD" --no-headers \
      | { grep "$RES_PREFIX" || true; } | awk '{print $1}' \
      | xargs -r kubectl --context="$CTX_MGMT" -n loop-runtime-system delete "$CRD" \
          --wait=false --grace-period=0 2>&1 | tail -1 || true
  fi
done

# ---- Step 4: Force-null finalizers on stuck CRs (3 passes) ----
echo "[3/6] Force-null finalizers (3 passes)..."
for _ in 1 2 3; do
  for CRD in tenants environments loopruntimeapplications exposedroutes applications.argoproj.io; do
    { kubectl --context="$CTX_MGMT" -n loop-runtime-system get "$CRD" --no-headers 2>/dev/null || true; } \
      | { grep "$RES_PREFIX" || true; } | awk '{print $1}' | while read -r name; do
      kubectl --context="$CTX_MGMT" -n loop-runtime-system patch "$CRD" "$name" \
        --type=json -p='[{"op":"replace","path":"/metadata/finalizers","value":null}]' \
        2>/dev/null || true
    done
  done
  sleep 3
done

# ---- Step 5: Force-finalize runtime namespaces (stuck Terminating) ----
echo "[4/6] Force-finalize runtime namespaces..."
NS_PREFIX="loop-runtime-${RES_PREFIX}"
{ kubectl --context="$CTX_RUNTIME" get ns --no-headers 2>/dev/null || true; } \
  | { grep "$NS_PREFIX" || true; } | awk '{print $1}' | while read -r ns; do
  kubectl --context="$CTX_RUNTIME" get ns "$ns" -o json 2>/dev/null \
    | jq '.spec.finalizers = []' \
    | kubectl --context="$CTX_RUNTIME" replace --raw "/api/v1/namespaces/$ns/finalize" -f - 2>/dev/null || true
done

# ---- Step 6: Database cleanup, through the API ----
# The API's eviction (POST /api/v1/admin/tenants/evict) deletes the tenants in
# one transaction that first locks them and queues what the database alone
# would forget: the objects of their source archives and their image
# repositories. A DELETE run here would leave those objects stored with
# nothing to find them. The call runs in a pod that reads the admin service
# secret from the api Secret, so it never appears in the pod spec, and the
# pattern reaches it as JSON built by jq. The API refuses "%"; enumerate
# instead. curl --fail-with-body makes any answer but 2xx the exit code of
# this step. The API must run with LOOP_RUNTIME_ADMIN_API=true.
echo "[5/6] Database cleanup (API eviction)..."
API_URL="${API_URL:-http://loop-runtime-api.loop-runtime-system.svc:3001}"
# A random suffix: two runs started in the same second must not share a pod name.
JOB="api-evict-$(date +%s)-$(od -An -N4 -tx4 /dev/urandom | tr -d ' \n')"
BODY=$(jq -cn --arg pattern "$PATTERN" '{pattern: $pattern}')
POD_OVERRIDES=$(jq -cn --arg job "$JOB" --arg url "$API_URL/api/v1/admin/tenants/evict" --arg body "$BODY" '{
  spec: {
    securityContext: {runAsNonRoot: true, runAsUser: 100, seccompProfile: {type: "RuntimeDefault"}},
    containers: [{
      name: $job,
      image: "curlimages/curl:8.11.1",
      env: [{name: "ADMIN_SECRET", valueFrom: {secretKeyRef: {name: "loop-runtime-api-secrets", key: "LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET"}}}],
      command: ["sh", "-c",
        "exec curl -sS --fail-with-body --max-time 600 -X POST -H \"X-Service-Auth: ${ADMIN_SECRET}\" -H \"Content-Type: application/json\" --data \"$1\" \"$0\"",
        $url, $body],
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: ["ALL"]}, readOnlyRootFilesystem: true}
    }]
  }
}')

kubectl --context="$CTX_MGMT" -n loop-runtime-system run "$JOB" --rm -i --restart=Never \
  --image=curlimages/curl:8.11.1 --timeout=660s --overrides="$POD_OVERRIDES"
echo

# ---- Final verification ----
echo "[6/6] Verification..."
echo -n "  Mgmt CRs remaining: "
kubectl --context="$CTX_MGMT" -n loop-runtime-system get tenants,environments,loopruntimeapplications,exposedroutes,applications.argoproj.io --no-headers 2>/dev/null | grep -c "$RES_PREFIX" || echo 0
echo -n "  Runtime ns remaining: "
kubectl --context="$CTX_RUNTIME" get ns --no-headers 2>/dev/null | grep -c "$NS_PREFIX" || echo 0
echo "=== DONE ==="
