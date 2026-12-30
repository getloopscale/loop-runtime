#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# bootstrap-aws-clusters.sh <pre-core|post-core|broker-tokens|data-plane-keys|ops-fingerprint>
#
# The in-cluster wiring of an environment whose infrastructure is AWS (profile
# awsSecretsManager): everything the platform needs that is NOT an AWS credential, which
# Secrets Manager delivers through External Secrets instead.
#
#   pre-core    before the core helmfile sync: the namespaces the core ExternalSecrets
#               write into, the Gitea admin credentials the gitea chart reads, and an empty
#               loop-runtime-api-tokens for loop-runtime-api to start with. With
#               ARGOCD_SECRET_FROM_STORE=true, also argocd/argocd-secret for External
#               Secrets to merge into.
#   post-core   after it: the scoped ServiceAccount kubeconfigs the core cluster reaches
#               build and the cells with, the ClusterCredentials loop-runtime-api discovers
#               the cells from, the ArgoCD cluster registrations, and the Gitea and
#               ArgoCD tokens (`loop-runtime-ops seed`). With ARGOCD_SECRET_FROM_STORE=true,
#               it then forces a refresh of argocd-secret's ExternalSecret and fails unless
#               loop-runtime-api's Argo CD token still authenticates.
#   broker-tokens once loop-runtime-api is Ready: one secret-fetch broker token per cell
#               (`loop-runtime-ops seed broker`), in core's loop-runtime-system/loop-runtime-broker-token
#               for the API and in each cell's external-secrets/loop-runtime-broker-token for
#               its broker store. Tokens already issued are kept. The seed restarts
#               loop-runtime-api and waits for it to settle, which is why it runs apart from
#               post-core, before which the API cannot be Ready.
#   data-plane-keys once loop-console is Ready: the address and platform-admin key of each
#               data-plane service loop-console fronts (`loop-runtime-ops seed
#               data-plane-admin-keys`), one Secret per service in loop-runtime-system,
#               minted with the service's bootstrap token the first time. A key that still
#               authenticates is kept. The seed then rolls loop-console onto the keys.
#               Then `loop-runtime-ops seed loopprompt-span-export` stores looptrace's
#               address and an observability:mint-write key in
#               loop-runtime-data-plane/loopprompt-span-export and rolls loopprompt onto them,
#               so each tenant's prompt spans land in the tenant's own workspace.
#   ops-fingerprint the SHA-256 of the loop-runtime-ops binary the seeds run, built from
#               this checkout without paths or VCS stamps, so it changes only with the code
#               the seeds are built from. infra/staging/on-change.sh reads it as an input of
#               post-core and broker-tokens.
#
# Contexts (one kubeconfig, one context per cluster):
#   CORE_CONTEXT    the core cluster (default: core)
#   BUILD_CONTEXT   the build cluster (default: build)
#   CELL_CONTEXTS   the cells, space-separated (default: "cell-0 cell-1"); each context
#                   name is the cell id.
#   OPERATOR_CELLS  the cells among them the cell operator delivers, space-separated
#                   (default: none). Their ClusterCredentials say `delivery: Operator`, the
#                   others `GitOps`; the API places new tenants only on GitOps cells.
#
# ARGOCD_SECRET_FROM_STORE   true where argocd-secret comes from the secret store
#                            (aws.argocdSecretFromStore in the helmfile environment).
#
# Idempotent: generated values are kept across runs, and every object is applied.
set -euo pipefail

PHASE="${1:?usage: $0 <pre-core|post-core|broker-tokens|data-plane-keys|ops-fingerprint>}"
CORE_CONTEXT="${CORE_CONTEXT:-core}"
BUILD_CONTEXT="${BUILD_CONTEXT:-build}"
CELL_CONTEXTS="${CELL_CONTEXTS:-cell-0 cell-1}"
OPERATOR_CELLS="${OPERATOR_CELLS:-}"
NS=loop-runtime-system

for operator_cell in $OPERATOR_CELLS; do
  [[ " $CELL_CONTEXTS " == *" $operator_cell "* ]] || {
    printf '[bootstrap-aws-clusters] OPERATOR_CELLS names %s, which is not one of the cells (%s)\n' "$operator_cell" "$CELL_CONTEXTS" >&2
    exit 1
  }
done

# cell_delivery <cell>: the delivery its ClusterCredential states.
cell_delivery() {
  if [[ " $OPERATOR_CELLS " == *" $1 "* ]]; then echo Operator; else echo GitOps; fi
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
chmod 700 "$WORK"

log() { printf '[bootstrap-aws-clusters] %s\n' "$*" >&2; }
core() { kubectl --context "$CORE_CONTEXT" "$@"; }

# The value of one key of a Secret, or "" when the Secret or the key is absent.
secret_value() {
  core -n "$1" get secret "$2" -o "jsonpath={.data.$3}" 2>/dev/null | base64 -d 2>/dev/null || true
}

pre_core() {
  for ns in loop-runtime-system loop-runtime-auth; do
    core create namespace "$ns" --dry-run=client -o yaml | core apply -f - >/dev/null
  done
  log "namespaces loop-runtime-system and loop-runtime-auth present"

  # Gitea's admin is an account of the in-cluster Gitea; its token is minted later by
  # `loop-runtime-ops seed gitea-token`, which adds it to this Secret.
  local password token
  password="$(secret_value "$NS" gitea-admin password)"
  [[ -n "$password" ]] || password="$(openssl rand -hex 24)"
  token="$(secret_value "$NS" gitea-admin token)"
  core -n "$NS" create secret generic gitea-admin \
    --from-literal=username=gitea_admin \
    --from-literal=password="$password" \
    ${token:+--from-literal=token="$token"} \
    --dry-run=client -o yaml | core apply -f - >/dev/null
  log "secret $NS/gitea-admin present"

  # loop-runtime-api stops at startup without this Secret and may not create it (#1402); the
  # argocd-token seed of post-core, which needs Argo CD up, writes the token into it later.
  # An existing one holds that token and stays as it is.
  if ! core -n "$NS" get secret loop-runtime-api-tokens >/dev/null 2>&1; then
    core -n "$NS" create secret generic loop-runtime-api-tokens >/dev/null
    log "secret $NS/loop-runtime-api-tokens created empty for the argocd-token seed"
  fi

  if argocd_secret_from_store; then prepare_argocd_secret; fi
}

argocd_secret_from_store() { [[ "${ARGOCD_SECRET_FROM_STORE:-false}" == true ]]; }

# External Secrets merges server.secretkey and the admin password into argocd-secret, and Argo
# CD writes its account tokens into the same Secret, so neither owns it: it is created here,
# with no owner. An owner reference left from when an ExternalSecret owned it is removed, or
# deleting that ExternalSecret would delete the tokens with it.
prepare_argocd_secret() {
  core create namespace argocd --dry-run=client -o yaml | core apply -f - >/dev/null
  if ! core -n argocd get secret argocd-secret >/dev/null 2>&1; then
    core -n argocd create secret generic argocd-secret >/dev/null
    log "secret argocd/argocd-secret created for External Secrets to merge into"
  elif [[ -n "$(core -n argocd get secret argocd-secret -o 'jsonpath={.metadata.ownerReferences}')" ]]; then
    core -n argocd patch secret argocd-secret --type=json \
      -p '[{"op":"remove","path":"/metadata/ownerReferences"}]' >/dev/null
    log "secret argocd/argocd-secret released from its owner"
  fi
  # Argo CD reads only the Secrets labelled part-of=argocd.
  core -n argocd label secret argocd-secret --overwrite \
    app.kubernetes.io/name=argocd-secret app.kubernetes.io/part-of=argocd >/dev/null
}

# await_forwarded_port <log> <pid> <seconds>: the local port a kubectl port-forward running as
# <pid> announces in <log>, printed once it does. It fails, saying why, when the port-forward
# exits first or announces no port within <seconds>. A log that is not there yet is read as
# empty.
await_forwarded_port() {
  local log_file="$1" pid="$2" seconds="$3" port="" deadline=$(( SECONDS + $3 ))
  while :; do
    # A log that is missing is not there yet: read as empty, so the wait goes on until the
    # port-forward exits or the deadline. A look at it before the read would leave a window
    # in which it goes missing between the two.
    port="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$log_file" 2>/dev/null | head -1)"
    if [[ -n "$port" ]]; then
      printf '%s' "$port"
      return 0
    fi
    if ! kill -0 "$pid" 2>/dev/null; then
      log "the port-forward to argocd-server exited before it announced a local port"
      return 1
    fi
    if (( SECONDS >= deadline )); then
      log "the port-forward to argocd-server announced no local port within ${seconds}s"
      return 1
    fi
    sleep 1
  done
}

# A refresh of argocd-secret's ExternalSecret must leave the keys Argo CD wrote, the account
# tokens among them. One is forced, then loop-runtime-api's token is tried on argocd-server.
verify_argocd_token_survives_refresh() {
  local before after attempt token port pf code
  before="$(core -n argocd get externalsecret argocd-secret -o 'jsonpath={.status.refreshTime}')"
  core -n argocd annotate externalsecret argocd-secret --overwrite "force-sync=$(date +%s%N)" >/dev/null
  for (( attempt = 1; ; attempt++ )); do
    after="$(core -n argocd get externalsecret argocd-secret -o 'jsonpath={.status.refreshTime}')"
    [[ -n "$after" && "$after" != "$before" ]] && break
    (( attempt < ${ESO_REFRESH_ATTEMPTS:-30} )) || { log "External Secrets did not refresh argocd/argocd-secret"; exit 1; }
    sleep "${ESO_REFRESH_PAUSE_SECONDS:-2}"
  done

  token="$(secret_value "$NS" loop-runtime-api-tokens argocd-token)"
  [[ -n "$token" ]] || { log "$NS/loop-runtime-api-tokens holds no argocd-token"; exit 1; }
  # The token goes in a header file, never on a command line.
  printf 'Authorization: Bearer %s\n' "$token" >"$WORK/argocd-auth"
  # The log is created here, before the port-forward starts: the backgrounded command opens
  # its redirection only once it runs, and a read of a log that is not there yet failed the
  # whole script with sed's status 2 and no message (#1970).
  : >"$WORK/port-forward.log"
  core -n argocd port-forward svc/argocd-server :80 >>"$WORK/port-forward.log" 2>&1 &
  pf=$!
  port="$(await_forwarded_port "$WORK/port-forward.log" "$pf" "${PORT_FORWARD_WAIT_SECONDS:-30}")" || {
    kill "$pf" 2>/dev/null
    log "cannot reach argocd-server: $(cat "$WORK/port-forward.log" 2>/dev/null)"
    exit 1
  }
  code="$(curl -sS -o /dev/null -w '%{http_code}' -H @"$WORK/argocd-auth" \
    "http://127.0.0.1:$port/api/v1/applications?fields=items.metadata.name" || true)"
  kill "$pf" 2>/dev/null || true
  [[ "$code" == 200 ]] || {
    log "loop-runtime-api's Argo CD token no longer authenticates after a refresh of argocd/argocd-secret (HTTP $code)"
    exit 1
  }
  log "loop-runtime-api's Argo CD token survives a refresh of argocd/argocd-secret"
}

# A kubeconfig for one context of the current KUBECONFIG, credentials inlined.
context_kubeconfig() {
  local ctx="$1" out="$WORK/$1.admin.yaml"
  kubectl config view --minify --flatten --context "$ctx" >"$out"
  printf '%s' "$out"
}

# A kubeconfig the core cluster's pods use for <cluster>: a ServiceAccount token on the
# target (lib/scoped-kubeconfig.sh), its context named after the cluster.
scoped_kubeconfig() {
  local cluster="$1" ctx="$2" admin
  admin="$(context_kubeconfig "$ctx")"
  "$SCRIPT_DIR/lib/scoped-kubeconfig.sh" "$cluster" "$admin" "$WORK/$cluster.scoped.yaml" >/dev/null
  printf '%s' "$WORK/$cluster.scoped.yaml"
}

# A kubeconfig of the registry writer of <cell>, a cell that delivers by operator: a bound
# token of 24 hours (lib/registry-writer-kubeconfig.sh), which the tenant operator renews,
# at the server and CA of the cell's scoped kubeconfig <scoped>. Every run issues a new
# token, so each deploy and rebuild starts its life again.
registry_writer_kubeconfig() {
  local cell="$1" scoped="$2" admin
  admin="$(context_kubeconfig "$cell")"
  "$SCRIPT_DIR/lib/registry-writer-kubeconfig.sh" "$cell" "$admin" "$scoped" "$WORK/$cell.registry-writer.yaml" >/dev/null
  printf '%s' "$WORK/$cell.registry-writer.yaml"
}

loop_runtime_ops() {
  local bin="$WORK/loop-runtime-ops"
  if [[ ! -x "$bin" ]]; then
    (cd "$REPO_ROOT/cmd/loop-runtime-ops" && GOWORK=off go build -buildvcs=false -trimpath -o "$bin" .)
  fi
  CORE_CONTEXT="$CORE_CONTEXT" "$bin" "$@"
}

# Every cluster is pinned to one Argo CD application controller: build to 0, then each cell
# to the next, index mod the controllers' replica count. Left to the sharding algorithm, two
# controllers disagreed on cell-1's shard and none reconciled it (#1002). Capacity rule:
# while there are no more clusters than replicas each has a controller of its own; past that
# they share controllers in turn, so raise controller.replicas in
# infra/helm/argocd/values.yaml with the clusters.
argocd_replicas() {
  local replicas
  replicas="$(core -n argocd get statefulset argocd-application-controller -o 'jsonpath={.spec.replicas}')"
  [[ "$replicas" =~ ^[1-9][0-9]*$ ]] || { log "ERROR: Argo CD's application controllers report '$replicas' replicas"; exit 1; }
  echo "$replicas"
}

post_core() {
  local build_kc first_cell="" replicas index=1
  replicas="$(argocd_replicas)"
  build_kc="$(scoped_kubeconfig build "$BUILD_CONTEXT")"
  log "scoped kubeconfig for build"

  core -n "$NS" create configmap loop-runtime-build-kubeconfig --from-file=config="$build_kc" \
    --dry-run=client -o yaml | core apply -f - >/dev/null
  KUBECTL_CONTEXT="$CORE_CONTEXT" ARGOCD_SHARD=0 "$SCRIPT_DIR/lib/argocd-register.sh" build "$build_kc"

  local cell cell_kc delivery writer_kc
  for cell in $CELL_CONTEXTS; do
    cell_kc="$(scoped_kubeconfig "$cell" "$cell")"
    log "scoped kubeconfig for $cell"
    delivery="$(cell_delivery "$cell")"
    writer_kc=""
    if [[ "$delivery" == Operator ]]; then
      writer_kc="$(registry_writer_kubeconfig "$cell" "$cell_kc")"
      log "registry writer kubeconfig for $cell"
    fi
    # The CR loop-runtime-api's DynamicRouter discovers the cell from; the platform operator
    # probes it and sets status.connected. The scoped kubeconfig carries the cluster CA.
    KUBECTL_CONTEXT="$CORE_CONTEXT" LOOP_RUNTIME_NS="$NS" INGRESS_DOMAIN="${LOOP_RUNTIME_INGRESS_DOMAIN:-}" \
      MANAGED_BY=bootstrap-aws-clusters TLS_INSECURE=false ARGOCD_SHARD=$((index % replicas)) DELIVERY="$delivery" \
      REGISTRY_WRITER_KUBECONFIG="$writer_kc" bash "$SCRIPT_DIR/lib/clustercredential-create.sh" "$cell" "$cell" "$cell_kc"
    index=$((index + 1))
    # The clustercredential controller registers the cell in Argo CD from that CR (Secret
    # cluster-<cell>) and keeps it current on rotation. argocd-register.sh would add a second
    # cluster with the same name, and Argo CD then resolves no Application destination.
    if [[ -z "$first_cell" ]]; then
      first_cell="$cell"
      core -n "$NS" create configmap loop-runtime-cell-0-kubeconfig --from-file=config="$cell_kc" \
        --dry-run=client -o yaml | core apply -f - >/dev/null
    fi
  done

  # loop-runtime-api's three cluster kubeconfigs: core is the pod's own ServiceAccount.
  cat >"$WORK/core.kubeconfig" <<'EOF'
apiVersion: v1
kind: Config
current-context: in-cluster
contexts:
  - name: in-cluster
    context:
      cluster: in-cluster
      user: in-cluster
      namespace: loop-runtime-system
clusters:
  - name: in-cluster
    cluster:
      server: https://kubernetes.default.svc
      certificate-authority: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
users:
  - name: in-cluster
    user:
      tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
EOF
  core -n "$NS" create secret generic loop-runtime-cluster-kubeconfigs \
    --from-file=core.kubeconfig="$WORK/core.kubeconfig" \
    --from-file=build.kubeconfig="$build_kc" \
    --from-file=cell-0.kubeconfig="$WORK/$first_cell.scoped.yaml" \
    --dry-run=client -o yaml | core apply -f - >/dev/null
  log "secret $NS/loop-runtime-cluster-kubeconfigs applied"

  loop_runtime_ops seed gitea-token
  loop_runtime_ops seed argocd-token
  loop_runtime_ops seed argocd-gitea-creds
  if argocd_secret_from_store; then verify_argocd_token_survives_refresh; fi
}

# The seed finds the cells in core's ClusterCredentials and reaches each one through the
# context named after its id, as CELL_CONTEXTS names them here; an empty prefix replaces
# the seed's k3d default (k3d-loop-runtime-<cell>).
broker_tokens() {
  LOOP_RUNTIME_CELL_CONTEXT_PREFIX="" loop_runtime_ops seed broker
}

case "$PHASE" in
  pre-core) pre_core ;;
  post-core) post_core ;;
  broker-tokens) broker_tokens ;;
  ops-fingerprint)
    (cd "$REPO_ROOT/cmd/loop-runtime-ops" && GOWORK=off go build -buildvcs=false -trimpath -o "$WORK/loop-runtime-ops" .)
    sha256sum "$WORK/loop-runtime-ops" | cut -d' ' -f1
    ;;
  data-plane-keys)
    loop_runtime_ops seed data-plane-admin-keys
    loop_runtime_ops seed loopprompt-span-export
    ;;
  *) log "unknown phase: $PHASE (pre-core|post-core|broker-tokens|data-plane-keys|ops-fingerprint)"; exit 1 ;;
esac
