#!/usr/bin/env bash
# CHG-2026-04-30-INFRA-NORMALIZE / Phase 5 T5.3b — ClusterCredential
# bootstrap. Creates a kubeconfig Secret + ClusterCredential CR for a
# given cell on the mgmt cluster, so K8sCellStore.LoadCells() picks it
# up next refresh and DynamicRouter exposes the cell.
#
# Closes:
#   • T0.1 audit Gap 2 ("wire-clusters.sh registers ArgoCD but does
#     NOT create a ClusterCredential CR")
#   • T0.1 audit Action Items A2 (design lib) + A3 (wire into
#     wire-clusters.sh — done by edit immediately after this file ships)
#
# Why a separate lib script (mirroring scoped-kubeconfig.sh /
# argocd-register.sh): caller signature is uniform across the wiring
# pipeline; each lib does one job; failures are diagnosable per step.
#
# Usage:
#   clustercredential-create.sh <cell-id> <cluster-name> <kubeconfig-path>
#
#   <cell-id>          must match ^cell-[a-z0-9-]+$
#   <cluster-name>     human-friendly identifier, e.g. "runtime" / "runtime-2"
#   <kubeconfig-path>  full kubeconfig file for the target cluster
#                      (typically the scoped kubeconfig produced by
#                      scoped-kubeconfig.sh — least-privilege)
#
# Required env:
#   KUBECONFIG         must point at the MGMT cluster (where the CC + Secret live)
#
# Optional env:
#   LOOP_RUNTIME_NS            namespace for ClusterCredential + Secret (default: loop-runtime-system)
#   INGRESS_DOMAIN     runtime.getloopscale.com/ingress-domain label value (default: empty)
#   ARGOCD_SCOPE       "true" | "false" (default: true) — enables CC.spec.scope.argocd
#   OPERATORS_SCOPE    "true" | "false" (default: true)
#   TLS_INSECURE       "true" | "false" (default: false). Sets
#                      CC.spec.tls.insecure — required for k3d-local clusters
#                      whose self-signed CAs rotate across container restarts
#                      (issue #67). Production (DOKS, Droplet) must leave it
#                      false to enforce TLS verification with the CA bundled
#                      in the kubeconfig.
#   MANAGED_BY         app.kubernetes.io/managed-by label value (default: empty)
#   ARGOCD_SHARD       spec.argoCDShard: the Argo CD application controller that owns the
#                      cluster, below the controllers' replica count (default: unset, the
#                      sharding algorithm decides)
#   API_SERVER         spec.apiServer (default: clusters[0].cluster.server of
#                      <kubeconfig-path>). Drill passes its stack's endpoint.
#   DELIVERY           spec.delivery: "GitOps" (default), a cell Argo CD syncs, or
#                      "Operator", a cell whose operator applies the revisions its agent
#                      pulls. The API places new tenants only on GitOps cells.
#   REGISTRY_WRITER_KUBECONFIG
#                      kubeconfig of the cell's registry writer (registry-writer-kubeconfig.sh),
#                      required with DELIVERY=Operator and refused without it. It goes to
#                      Secret <cell-id>-registry-writer-kubeconfig, named by
#                      spec.registryWriter.secretRef; the tenant operator renews its token.
#   MGMT_KUBECONFIG    reach MGMT through this kubeconfig file instead of the
#                      KUBECTL_CONTEXT context (drill: the DOKS mgmt kubeconfig)
#   DRY_RUN            "true" renders the Secrets + ClusterCredential to stdout and touches
#                      no cluster (default: false). The Secrets' data is redacted: a dry run
#                      never prints a credential.
#
# This is the ONLY constructor of a cell's ClusterCredential. The local and
# drill bootstrap libraries (infra/scripts/lib/bootstrap-cell-cc*.sh) call it;
# they used to carry heredoc copies whose labels and TLS settings disagreed.
#
# Idempotent: re-running with same args produces same end state
# (kubectl apply patches existing).
#
# Exit codes:
#   0 — CC + Secret applied; will be observed by K8sCellStore within 60s
#   1 — usage error
#   2 — kubectl unavailable / mgmt unreachable
#   3 — kubeconfig file missing or unreadable
#   4 — apply failed

set -uo pipefail

CELL_ID="${1:-}"
CLUSTER_NAME="${2:-}"
KUBECONFIG_PATH="${3:-}"

# Issue #117 (generalizing #115) — pin the target cluster BY CONSTRUCTION.
#
# Same asymmetry as argocd-register.sh: $KUBECONFIG_PATH is the credential FOR
# the cell being registered, while the ClusterCredential CR + its Secret must
# be created on MGMT, where the operators that consume them run. The header of
# this script used to merely *document* "KUBECONFIG must point at the MGMT
# cluster" and trust the caller — which is precisely the #117 shape: correct on
# a clean machine, silently wrong on a box carrying context residue. A
# ClusterCredential written to the wrong cluster is invisible to the operator
# reconcile loop, so the cell simply never comes up and nothing reports why.
KUBECTL_CONTEXT="${KUBECTL_CONTEXT:-k3d-loop-runtime-core}"
MGMT_KUBECONFIG="${MGMT_KUBECONFIG:-}"
if [[ -n "$MGMT_KUBECONFIG" ]]; then
  # Drill: MGMT is reached through its own kubeconfig file, pinned to the context
  # that file names. Resolved below, once fail() exists, and never inherited.
  export KUBECONFIG="$MGMT_KUBECONFIG"
  KUBECTL_CONTEXT=""
fi
kubectl() { command kubectl --context="$KUBECTL_CONTEXT" "$@"; }

log() { printf '[cc-create] %s\n' "$*" >&2; }
fail() { log "ERROR: $*"; exit "${2:-1}"; }

LOOP_RUNTIME_NS="${LOOP_RUNTIME_NS:-loop-runtime-system}"
INGRESS_DOMAIN="${INGRESS_DOMAIN:-}"
MANAGED_BY="${MANAGED_BY:-}"
ARGOCD_SCOPE="${ARGOCD_SCOPE:-true}"
OPERATORS_SCOPE="${OPERATORS_SCOPE:-true}"
TLS_INSECURE="${TLS_INSECURE:-false}"
DRY_RUN="${DRY_RUN:-false}"
ARGOCD_SHARD="${ARGOCD_SHARD:-}"
DELIVERY="${DELIVERY:-GitOps}"
REGISTRY_WRITER_KUBECONFIG="${REGISTRY_WRITER_KUBECONFIG:-}"

# Validate the booleans strictly — anything but "true"/"false" is a caller bug we
# want to surface, not silently coerce.
case "$TLS_INSECURE" in
  true|false) ;;
  *) fail "TLS_INSECURE must be 'true' or 'false' (got: '$TLS_INSECURE')" 1 ;;
esac
case "$DRY_RUN" in
  true|false) ;;
  *) fail "DRY_RUN must be 'true' or 'false' (got: '$DRY_RUN')" 1 ;;
esac

case "$DELIVERY" in
  GitOps|Operator) ;;
  *) fail "DELIVERY must be 'GitOps' or 'Operator' (got: '$DELIVERY')" 1 ;;
esac
# A cell that delivers by operator is reached as its registry writer; the CRD refuses its
# credential without one, so the refusal comes here first, with the fix.
if [[ "$DELIVERY" == "Operator" && -z "$REGISTRY_WRITER_KUBECONFIG" ]]; then
  fail "DELIVERY=Operator needs REGISTRY_WRITER_KUBECONFIG, the kubeconfig of the cell's registry writer (registry-writer-kubeconfig.sh)" 1
fi
if [[ "$DELIVERY" != "Operator" && -n "$REGISTRY_WRITER_KUBECONFIG" ]]; then
  fail "REGISTRY_WRITER_KUBECONFIG is set for a cell with DELIVERY=$DELIVERY; only a cell that delivers by operator has a registry writer" 1
fi
if [[ -n "$ARGOCD_SHARD" && ! "$ARGOCD_SHARD" =~ ^[0-9]+$ ]]; then
  fail "ARGOCD_SHARD must be a whole number (got: '$ARGOCD_SHARD')" 1
fi

# Usage gate.
[[ -n "$CELL_ID" && -n "$CLUSTER_NAME" && -n "$KUBECONFIG_PATH" ]] || \
  fail "usage: $0 <cell-id> <cluster-name> <kubeconfig-path>" 1

# Cell ID pattern — same regex as cells.cell_id CHECK constraint and
# ClusterCredentialSpec.CellID kubebuilder validation. Reject early to
# avoid creating CRs the K8s admission controller would reject anyway.
if ! [[ "$CELL_ID" =~ ^cell-[a-z0-9-]+$ ]]; then
  fail "invalid cell-id: $CELL_ID (must match ^cell-[a-z0-9-]+$)" 1
fi

# kubeconfig file must exist + be readable.
[[ -r "$KUBECONFIG_PATH" ]] || fail "kubeconfig not readable: $KUBECONFIG_PATH" 3
if [[ -n "$REGISTRY_WRITER_KUBECONFIG" ]]; then
  [[ -r "$REGISTRY_WRITER_KUBECONFIG" ]] || fail "registry writer kubeconfig not readable: $REGISTRY_WRITER_KUBECONFIG" 3
fi

if [[ "$DRY_RUN" == "false" ]]; then
  command -v kubectl >/dev/null 2>&1 || fail "kubectl not found in PATH" 2
  if [[ -n "$MGMT_KUBECONFIG" ]]; then
    KUBECTL_CONTEXT="$(command kubectl config current-context 2>/dev/null || true)"
    [[ -n "$KUBECTL_CONTEXT" ]] || fail "MGMT_KUBECONFIG=$MGMT_KUBECONFIG names no current-context" 2
  fi
  if ! kubectl cluster-info --request-timeout=5s >/dev/null 2>&1; then
    fail "mgmt cluster unreachable (context=${MGMT_KUBECONFIG:-$KUBECTL_CONTEXT})" 2
  fi
fi

# Extract API server URL from the target kubeconfig unless the caller supplied
# one. Prefer yq, fallback to Python (matches argocd-register.sh +
# scoped-kubeconfig.sh pattern).
read_apiserver() {
  if command -v yq >/dev/null 2>&1; then
    yq -r '.clusters[0].cluster.server' "$KUBECONFIG_PATH"
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c "
import yaml, sys
with open(sys.argv[1]) as f:
    doc = yaml.safe_load(f)
print(doc['clusters'][0]['cluster']['server'])
" "$KUBECONFIG_PATH"
  else
    fail "neither yq nor python3 available — cannot parse kubeconfig" 2
  fi
}

APISERVER="${API_SERVER:-$(read_apiserver)}"
[[ -n "$APISERVER" ]] || fail "could not determine apiServer from kubeconfig" 3

# Derived names.
SECRET_NAME="${CLUSTER_NAME}-kubeconfig"
CC_NAME="${CLUSTER_NAME}"

# The canonical label set: runtime.getloopscale.com/cell always (the multi-cell runbook selects
# on it), the ingress domain and the manager when the caller names them.
LABELS="    runtime.getloopscale.com/cell: ${CELL_ID}"
if [[ -n "$INGRESS_DOMAIN" ]]; then
  LABELS+=$'\n'"    runtime.getloopscale.com/ingress-domain: ${INGRESS_DOMAIN}"
fi
if [[ -n "$MANAGED_BY" ]]; then
  LABELS+=$'\n'"    app.kubernetes.io/managed-by: ${MANAGED_BY}"
fi

# secret_manifest <name> <kubeconfig-path>: a kubeconfig Secret of the cell. A dry run
# redacts its data, so the rendered manifests never carry a token.
secret_manifest() {
  local data
  if [[ "$DRY_RUN" == "true" ]]; then
    data="REDACTED"
  else
    data="$(base64 -w0 <"$2")" || fail "cannot read $2" 3
  fi
  printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: %s\n  namespace: %s\n  labels:\n%s\ntype: Opaque\ndata:\n  kubeconfig: %s\n' \
    "$1" "$LOOP_RUNTIME_NS" "$LABELS" "$data"
}

# Step 1: kubeconfig Secret. K8sCellStore reads it via CC.spec.secretRef.
SECRET_MANIFEST="$(secret_manifest "$SECRET_NAME" "$KUBECONFIG_PATH")" || exit $?
WRITER_SECRET_NAME="${CELL_ID}-registry-writer-kubeconfig"
WRITER_MANIFEST=""
REGISTRY_WRITER_SPEC=""
if [[ -n "$REGISTRY_WRITER_KUBECONFIG" ]]; then
  WRITER_MANIFEST="$(secret_manifest "$WRITER_SECRET_NAME" "$REGISTRY_WRITER_KUBECONFIG")" || exit $?
  REGISTRY_WRITER_SPEC="
  registryWriter:
    secretRef:
      name: ${WRITER_SECRET_NAME}
      namespace: ${LOOP_RUNTIME_NS}"
fi

# Step 2: ClusterCredential CR. The controller then probes the cluster and
# sets status.connected. We do NOT set status here — that's operator-managed.
#
# spec.scope.argocd: forwards kubeconfig to ArgoCD as a managed cluster.
# spec.scope.operators: makes kubeconfig accessible to operators (the
#   tenant-controller etc. read it to provision tenant resources).
CC_MANIFEST="apiVersion: runtime.getloopscale.com/v1
kind: ClusterCredential
metadata:
  name: ${CC_NAME}
  namespace: ${LOOP_RUNTIME_NS}
  labels:
${LABELS}
spec:
  clusterName: ${CLUSTER_NAME}
  apiServer: ${APISERVER}
  cellID: ${CELL_ID}${ARGOCD_SHARD:+
  argoCDShard: ${ARGOCD_SHARD}}
  delivery: ${DELIVERY}${REGISTRY_WRITER_SPEC}
  secretRef:
    name: ${SECRET_NAME}
    namespace: ${LOOP_RUNTIME_NS}
  scope:
    argocd: ${ARGOCD_SCOPE}
    operators: ${OPERATORS_SCOPE}
  tls:
    insecure: ${TLS_INSECURE}"

if [[ "$DRY_RUN" == "true" ]]; then
  printf '%s\n---\n' "$SECRET_MANIFEST"
  [[ -z "$WRITER_MANIFEST" ]] || printf '%s\n---\n' "$WRITER_MANIFEST"
  printf '%s\n' "$CC_MANIFEST"
  exit 0
fi

log "applying Secret ${LOOP_RUNTIME_NS}/${SECRET_NAME} from ${KUBECONFIG_PATH}"
printf '%s\n' "$SECRET_MANIFEST" | kubectl apply -f - >/dev/null \
  || fail "failed to apply Secret $SECRET_NAME" 4

if [[ -n "$WRITER_MANIFEST" ]]; then
  log "applying Secret ${LOOP_RUNTIME_NS}/${WRITER_SECRET_NAME} from ${REGISTRY_WRITER_KUBECONFIG}"
  printf '%s\n' "$WRITER_MANIFEST" | kubectl apply -f - >/dev/null \
    || fail "failed to apply Secret $WRITER_SECRET_NAME" 4
fi

log "applying ClusterCredential ${LOOP_RUNTIME_NS}/${CC_NAME} (cellID=${CELL_ID})"
printf '%s\n' "$CC_MANIFEST" | kubectl apply -f - >/dev/null \
  || fail "failed to apply ClusterCredential $CC_NAME" 4

log "applied — controller will probe within 60s; check via:"
log "  kubectl get clustercredential -n ${LOOP_RUNTIME_NS} ${CC_NAME} -o jsonpath='{.status.connected}'"
log "DONE"
exit 0
