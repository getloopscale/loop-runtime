#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# cell-identity.sh
#
# Gives OpenBao what it needs to issue the cells' delivery identity on staging
# (getloopscale/loop-runtime#1094). The openbao-init release mounts jwt-core and jwt-<cell> for
# the cells environments/staging.yaml names under cellIdentity.cells; this script, run by
# infra/staging/openbao.sh on every deploy after that release, writes each mount's keys and
# issuer and points each of those cells at OpenBao:
#
#   1. For core and every such cell, the keys the cluster signs service account tokens with
#      (`kubectl get --raw /openid/v1/jwks`, as PEM by `loop-runtime-ops jwks-pem`) and its
#      issuer, read from the cluster itself, so a rebuilt cluster never keeps its old keys. A
#      mount openbao-init did not create fails the run.
#   2. On core and every such cell, Secret loop-runtime-system/openbao-ca: the CA of OpenBao's
#      server certificate (secrets-system/openbao-tls), by which the cluster's cert-manager
#      Vault Issuers trust OpenBao.
#   4. On every such cell, Service loop-runtime-system/loop-runtime-cell-gateway with no
#      selector, at core's nodes on the gateway's NodePort (cellIdentity.gatewayNodePort): the
#      delivery agent dials the name the gateway's certificate carries.
#   3. On every such cell, Service secrets-system/openbao with no selector and its
#      EndpointSlice at the secrets cluster's nodes on the NodePort, as core has it: the cell's
#      cert-manager dials openbao.secrets-system.svc.cluster.local:8200, the name the server
#      certificate carries.
#
# The root token travels on standard input and is never printed or passed as an argument.
set -euo pipefail

SECRETS_CONTEXT="${SECRETS_CONTEXT:-secrets}"
INIT_FILE="${OPENBAO_INIT_FILE:-/var/lib/loop-runtime-staging/openbao-init.json}"
NODE_PORT="${OPENBAO_NODE_PORT:-30200}"
ENVIRONMENT_FILE="${CELL_IDENTITY_ENVIRONMENT_FILE:-infra/helmfile/environments/staging.yaml}"
# The loop-runtime-ops binary (jwks-pem); empty builds it from this checkout.
OPS="${LOOP_RUNTIME_OPS:-}"

log() { printf 'staging-cell-identity: %s\n' "$*" >&2; }
die() { log "$*"; exit 1; }

# bao_root <stdin file> <args...>: bao as root on openbao-0; the token is the first line of stdin,
# the rest of stdin is the command's own.
bao_root() {
  local input=$1; shift
  { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["root_token"])' "$INIT_FILE"; cat "$input"; } |
    kubectl --context "$SECRETS_CONTEXT" -n secrets-system exec -i -c openbao openbao-0 -- \
      sh -c 'read -r BAO_TOKEN; export BAO_TOKEN BAO_SKIP_VERIFY=true; exec bao "$@"' bao "$@"
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
: > "$work/empty"

# Read into variables first: a failure inside [[ ]] or <( ) would not stop the script, and an
# environment yq cannot read would pass for the identity off.
enabled=$(yq '.cellIdentity.enabled // false' "$ENVIRONMENT_FILE") || die "cannot read cellIdentity from $ENVIRONMENT_FILE"
if [[ "$enabled" != true ]]; then
  log "cellIdentity is off in $ENVIRONMENT_FILE: no cell has a delivery identity here"
  exit 0
fi
cell_list=$(yq '.cellIdentity.cells[]' "$ENVIRONMENT_FILE") || die "cannot read cellIdentity.cells from $ENVIRONMENT_FILE"
mapfile -t cells <<<"$cell_list"
[[ -n "$cell_list" ]] || cells=()
[[ ${#cells[@]} -gt 0 ]] || die "cellIdentity is on in $ENVIRONMENT_FILE and names no cell"
clusters=(core "${cells[@]}")

if [[ -z "$OPS" ]]; then
  OPS="$work/loop-runtime-ops"
  (cd cmd/loop-runtime-ops && GOWORK=off go build -o "$OPS" .) || die "could not build loop-runtime-ops from this checkout"
fi

bao_root "$work/empty" auth list -format=json > "$work/mounts.json"
for cluster in "${clusters[@]}"; do
  python3 -c 'import json,sys; m=json.load(open(sys.argv[1])).get(sys.argv[2]+"/"); sys.exit(0 if m and m.get("type")=="jwt" else 1)' \
    "$work/mounts.json" "jwt-$cluster" || die "OpenBao has no JWT mount jwt-$cluster: the openbao-init release did not provision it"
done

gateway_port=$(yq '.cellIdentity.gatewayPort // ""' "$ENVIRONMENT_FILE") || die "cannot read cellIdentity.gatewayPort from $ENVIRONMENT_FILE"
gateway_node_port=$(yq '.cellIdentity.gatewayNodePort // ""' "$ENVIRONMENT_FILE") || die "cannot read cellIdentity.gatewayNodePort from $ENVIRONMENT_FILE"
[[ "$gateway_port" =~ ^[0-9]+$ && "$gateway_node_port" =~ ^[0-9]+$ ]] ||
  die "cellIdentity in $ENVIRONMENT_FILE must give gatewayPort and gatewayNodePort as numbers"
# Core's worker nodes, where the cell gateway's NodePort answers.
mapfile -t core_ips < <(kubectl --context core get nodes \
  -l '!node-role.kubernetes.io/control-plane' \
  -o 'jsonpath={range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}')
[[ ${#core_ips[@]} -gt 0 && -n "${core_ips[0]}" ]] || die "the core cluster has no worker node"

mapfile -t node_ips < <(kubectl --context "$SECRETS_CONTEXT" get nodes \
  -l '!node-role.kubernetes.io/control-plane' \
  -o 'jsonpath={range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}')
[[ ${#node_ips[@]} -gt 0 ]] || die "the secrets cluster has no worker node"

# The CA of OpenBao's server certificate, from the secrets cluster: every cluster's cert-manager
# Vault Issuer trusts OpenBao by it (loop-runtime-system/openbao-ca, key ca.crt). A rebuild makes
# a new one, so it is written on every run.
kubectl --context "$SECRETS_CONTEXT" -n secrets-system get secret openbao-tls -o 'jsonpath={.data.ca\.crt}' |
  base64 -d > "$work/openbao-ca.crt"
grep -q 'BEGIN CERTIFICATE' "$work/openbao-ca.crt" || die "secrets-system/openbao-tls holds no CA certificate"

# Read whole, then searched: grep -q on the pipe would close it at the match while kubectl
# still writes, and pipefail would take kubectl's SIGPIPE for a missing context.
contexts=$(kubectl config get-contexts -o name) || die "cannot list the kubectl contexts"
for cluster in "${clusters[@]}"; do
  grep -qxF "$cluster" <<<"$contexts" ||
    die "there is no kubectl context $cluster to read the keys of jwt-$cluster from"
  kubectl --context "$cluster" get --raw /openid/v1/jwks > "$work/$cluster.jwks"
  "$OPS" jwks-pem < "$work/$cluster.jwks" > "$work/$cluster.pem" || die "the keys of $cluster are not usable (jwks-pem)"
  # OpenBao reads jwt_validation_pubkeys as a list separated by commas: one entry per key, or a
  # cluster rotating its key (two published) would be refused as one value of two PEM blocks.
  python3 -c '
import re, sys
blocks = re.findall(r"-----BEGIN PUBLIC KEY-----.*?-----END PUBLIC KEY-----", open(sys.argv[1]).read(), re.S)
if not blocks:
    sys.exit("no public key")
sys.stdout.write(",".join(blocks))
' "$work/$cluster.pem" > "$work/$cluster.keys" || die "jwks-pem printed no key for $cluster"
  issuer=$(kubectl --context "$cluster" get --raw /.well-known/openid-configuration |
    python3 -c 'import json,sys; print(json.load(sys.stdin)["issuer"])')
  [[ -n "$issuer" ]] || die "$cluster publishes no service account issuer"
  bao_root "$work/$cluster.keys" write "auth/jwt-$cluster/config" jwt_validation_pubkeys=- bound_issuer="$issuer" >/dev/null
  log "jwt-$cluster validates the tokens of $cluster ($issuer, $(grep -c 'BEGIN PUBLIC KEY' "$work/$cluster.pem") key(s))"
  # A rebuilt cell has no loop-runtime-system until its own sync, which runs after this script.
  kubectl --context "$cluster" create namespace loop-runtime-system --dry-run=client -o yaml |
    kubectl --context "$cluster" apply -f - >/dev/null
  kubectl --context "$cluster" -n loop-runtime-system create secret generic openbao-ca \
    --from-file=ca.crt="$work/openbao-ca.crt" --dry-run=client -o yaml | kubectl --context "$cluster" apply -f - >/dev/null
  log "$cluster loop-runtime-system/openbao-ca holds OpenBao's CA"

  [[ "$cluster" == core ]] && continue
  endpoints=""
  for ip in "${node_ips[@]}"; do
    endpoints+="  - addresses: [\"$ip\"]"$'\n'"    conditions: {ready: true}"$'\n'
  done
  kubectl --context "$cluster" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: secrets-system
---
apiVersion: v1
kind: Service
metadata:
  name: openbao
  namespace: secrets-system
  annotations:
    loop-runtime.dev/points-at: "OpenBao on the secrets cluster (infra/staging/cell-identity.sh)"
spec:
  ports:
    - name: https
      port: 8200
      targetPort: $NODE_PORT
      protocol: TCP
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: openbao-secrets-cluster
  namespace: secrets-system
  labels:
    kubernetes.io/service-name: openbao
addressType: IPv4
ports:
  - name: https
    port: $NODE_PORT
    protocol: TCP
endpoints:
$endpoints
EOF
  log "$cluster secrets-system/openbao points at ${node_ips[*]}:$NODE_PORT"

  # The cell's way to core's cell gateway: the name its server certificate carries, at core's
  # nodes on the gateway's NodePort.
  gateway_endpoints=""
  for ip in "${core_ips[@]}"; do
    gateway_endpoints+="  - addresses: [\"$ip\"]"$'\n'"    conditions: {ready: true}"$'\n'
  done
  kubectl --context "$cluster" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Service
metadata:
  name: loop-runtime-cell-gateway
  namespace: loop-runtime-system
  annotations:
    loop-runtime.dev/points-at: "core's cell gateway (infra/staging/cell-identity.sh)"
spec:
  ports:
    - name: cell-gateway
      port: $gateway_port
      targetPort: $gateway_node_port
      protocol: TCP
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: loop-runtime-cell-gateway-core
  namespace: loop-runtime-system
  labels:
    kubernetes.io/service-name: loop-runtime-cell-gateway
addressType: IPv4
ports:
  - name: cell-gateway
    port: $gateway_node_port
    protocol: TCP
endpoints:
$gateway_endpoints
EOF
  log "$cluster loop-runtime-system/loop-runtime-cell-gateway points at ${core_ips[*]}:$gateway_node_port"
done
