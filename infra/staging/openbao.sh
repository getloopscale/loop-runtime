#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# openbao.sh
#
# Installs OpenBao on the staging secrets cluster and wires the core cluster's
# loop-runtime-api to its transit engine, the way production runs it (ADR 2026-11-25
# tenant secrets on OpenBao): a dedicated cluster, HA Raft, the awskms auto-unseal.
#
#   1. secrets.helmfile (env staging) on the secrets cluster: cert-manager, the issuer,
#      the TLS certificate and OpenBao, which unseals itself with the KMS key
#      OPENBAO_AWS_KMS_KEY_ID (infra-live security/kms-openbao-unseal), authenticated by
#      the access key OPENBAO_SEAL_ACCESS_KEY_ID / OPENBAO_SEAL_SECRET_ACCESS_KEY
#      (identity/secrets-openbao-seal-user) through secrets-system/openbao-aws-creds.
#   2. A fresh vault (every rebuild) is initialised by vault-bootstrap-dev.sh with
#      recovery keys; the init file (root token, recovery keys) stays on the host, mode
#      0600, at OPENBAO_INIT_FILE. The script also runs the openbao-init job, creates the
#      loop-runtime-api AppRole and writes its secret_id and the SPKI pin into core.
#   3. The AppRole's role_id joins the secret_id in core's loop-runtime-openbao-approle.
#   4. On core, Service secrets-system/openbao has no selector: its EndpointSlice names
#      the secrets cluster's nodes at the NodePort, so loop-runtime-api dials
#      openbao.secrets-system.svc.cluster.local:8200, the name the certificate carries.
#
# OpenBao audits every request to its pod log and to a volume (#553). When the rendered
# StatefulSet differs from the running pod, the pod is replaced (roll_server): the chart's
# update strategy is OnDelete, so nothing else would do it. The KMS seal unseals the new
# pod; until then, about half a minute, loop-runtime-api cannot encrypt or decrypt a
# tenant secret.
#
# Steps 2 and 3 run only when the vault is new or core lacks either AppRole half; a
# deploy of a running staging syncs openbao-init, refreshes the endpoints and runs
# infra/staging/cell-identity.sh (the cells' delivery identity, #1094).
set -euo pipefail

SECRETS_CONTEXT="${SECRETS_CONTEXT:-secrets}"
CORE_CONTEXT="${CORE_CONTEXT:-core}"
INIT_FILE="${OPENBAO_INIT_FILE:-/var/lib/loop-runtime-staging/openbao-init.json}"
NODE_PORT="${OPENBAO_NODE_PORT:-30200}"
ROLL_TIMEOUT_SECONDS="${OPENBAO_ROLL_TIMEOUT_SECONDS:-300}"
ROLL_POLL_SECONDS="${OPENBAO_ROLL_POLL_SECONDS:-3}"
: "${OPENBAO_AWS_KMS_KEY_ID:?the awskms seal key (infra-live security/kms-openbao-unseal key_arn)}"
export OPENBAO_AWS_KMS_KEY_ID
: "${OPENBAO_SEAL_ACCESS_KEY_ID:?access key id of the seal user (infra-live identity/secrets-openbao-seal-user)}"
: "${OPENBAO_SEAL_SECRET_ACCESS_KEY:?secret access key of the seal user}"

log() { printf 'staging-openbao: %s\n' "$*" >&2; }
# The helmfile declares the k3d context; staging names its clusters by role, so the
# context is passed, as vault-bootstrap-dev.sh does for the openbao-init release.
hf() { helmfile -f infra/helmfile/secrets.helmfile.yaml.gotmpl -e staging --kube-context "$SECRETS_CONTEXT" "$@"; }
bao_status() {
  kubectl --context "$SECRETS_CONTEXT" -n secrets-system exec openbao-0 -- \
    env BAO_SKIP_VERIFY=true bao status -format=json 2>/dev/null || true
}

sk() { kubectl --context "$SECRETS_CONTEXT" -n secrets-system "$@"; }

# roll_server: replaces openbao-0 when it does not run the StatefulSet's current revision, and
# waits until the new pod is unsealed. Staging runs one voter; with more, the standbys go
# first and the leader last. A fresh vault is uninitialised here and the bootstrap below
# unseals it, so only a vault that was unsealed before has to be unsealed after.
roll_server() {
  local want have uid before deadline status
  deadline=$(( $(date +%s) + ROLL_TIMEOUT_SECONDS ))
  # The controller writes the revision of a StatefulSet a moment after the sync.
  until [[ "$(sk get statefulset openbao -o 'jsonpath={.metadata.generation}')" == "$(sk get statefulset openbao -o 'jsonpath={.status.observedGeneration}')" ]]; do
    (( $(date +%s) < deadline )) || { log "the openbao StatefulSet's revision was not computed"; return 1; }
    sleep "$ROLL_POLL_SECONDS"
  done
  want=$(sk get statefulset openbao -o 'jsonpath={.status.updateRevision}')
  have=$(sk get pod openbao-0 --ignore-not-found -o 'jsonpath={.metadata.labels.controller-revision-hash}')
  [[ -n "$want" ]] || { log "the openbao StatefulSet has no revision"; return 1; }
  if [[ -z "$have" || "$have" == "$want" ]]; then
    return 0
  fi
  before=$(bao_status)
  uid=$(sk get pod openbao-0 -o 'jsonpath={.metadata.uid}')
  log "replacing openbao-0: it runs revision $have, the StatefulSet is at $want"
  sk delete pod openbao-0 --wait=true --timeout=120s >/dev/null
  while :; do
    if [[ "$(sk get pod openbao-0 --ignore-not-found -o 'jsonpath={.metadata.uid}')" != "$uid" ]]; then
      status=$(bao_status)
      if [[ "$status" == *'"sealed": false'* ]] || [[ -n "$status" && "$before" != *'"sealed": false'* ]]; then
        log "openbao-0 runs $want and is unsealed"
        return 0
      fi
    fi
    if (( $(date +%s) >= deadline )); then
      log "openbao-0 did not come back unsealed within ${ROLL_TIMEOUT_SECONDS}s; its data volume is untouched."
      log "way back: delete statefulset openbao --cascade=orphan, helm -n secrets-system rollback openbao, delete pod openbao-0"
      sk get pod openbao-0 -o wide >&2 || true
      sk logs openbao-0 -c openbao --tail=20 2>/dev/null | grep -v '^{' >&2 || true
      return 1
    fi
    sleep "$ROLL_POLL_SECONDS"
  done
}

hf --selector name=cert-manager sync
hf --selector name=cluster-issuer sync
hf --selector name=openbao-cert sync
# Staging only: the seal's access key (secrets.helmfile, emulator block), read by the
# OpenBao pods at start.
kubectl --context "$SECRETS_CONTEXT" -n secrets-system create secret generic openbao-aws-creds \
  --from-literal=access_key_id="$OPENBAO_SEAL_ACCESS_KEY_ID" \
  --from-literal=secret_access_key="$OPENBAO_SEAL_SECRET_ACCESS_KEY" \
  --dry-run=client -o yaml | kubectl --context "$SECRETS_CONTEXT" apply -f - >/dev/null
kubectl --context "$SECRETS_CONTEXT" -n secrets-system wait --for=condition=Ready certificate/openbao --timeout=180s
# A StatefulSet refuses a new volumeClaimTemplate. One installed before the audit volume is
# deleted and its pod left running; the sync recreates it and it adopts the pod.
claims=$(sk get statefulset openbao --ignore-not-found -o 'jsonpath={range .spec.volumeClaimTemplates[*]}{.metadata.name}{" "}{end}')
if [[ -n "$claims" && " $claims " != *" audit "* ]]; then
  log "the openbao StatefulSet has no audit volume claim; recreating it around the running pod"
  sk delete statefulset openbao --cascade=orphan >/dev/null
fi
hf --selector name=openbao sync
roll_server

approle_halves=$(kubectl --context "$CORE_CONTEXT" -n loop-runtime-system get secret loop-runtime-openbao-approle \
  -o 'go-template={{if .data.OPENBAO_VAULT_ROLE_ID}}role {{end}}{{if .data.OPENBAO_VAULT_SECRET_ID}}secret{{end}}' 2>/dev/null || true)
initialized=$(bao_status | python3 -c 'import json,sys; print(json.loads(sys.stdin.read() or "{}").get("initialized", False))')
if [[ "$initialized" == "True" && "$approle_halves" == "role secret" ]]; then
  log "vault initialised and loop-runtime-api holds both AppRole halves; bootstrap skipped"
else
  log "bootstrapping the vault (initialised: $initialized, core AppRole: '${approle_halves}')"
  install -d -m 0700 "$(dirname "$INIT_FILE")"
  OPENBAO_CONTEXT="$SECRETS_CONTEXT" TARGET_CONTEXT="$CORE_CONTEXT" AUTO_UNSEAL_MODE=awskms \
    HELMFILE_ENV=staging UNSEAL_FILE="$INIT_FILE" bash infra/scripts/local/vault-bootstrap-dev.sh
  sealed=$(bao_status | python3 -c 'import json,sys; print(json.loads(sys.stdin.read() or "{}").get("sealed", True))')
  [[ "$sealed" == "False" ]] || { log "OpenBao is still sealed after init: the awskms seal did not unseal it"; exit 1; }
  root_token=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["root_token"])' "$INIT_FILE")
  role_id=$(kubectl --context "$SECRETS_CONTEXT" -n secrets-system exec openbao-0 -- \
    env BAO_TOKEN="$root_token" BAO_SKIP_VERIFY=true bao read -field=role_id auth/approle/role/loop-runtime-api/role-id)
  [[ -n "$role_id" ]] || { log "the loop-runtime-api AppRole has no role_id"; exit 1; }
  kubectl --context "$CORE_CONTEXT" -n loop-runtime-system patch secret loop-runtime-openbao-approle --type merge \
    -p "{\"stringData\":{\"OPENBAO_VAULT_ROLE_ID\":\"$role_id\"}}" >/dev/null
  log "AppRole role_id written to $CORE_CONTEXT loop-runtime-system/loop-runtime-openbao-approle"
fi

# The snapshot CronJob (openbao-snapshot-agent, #529) logs in through the `kubernetes`
# auth mount as role bao-snapshot. openbao-init enables the mount and the role but cannot
# write its config; with only the host, OpenBao reviews the pod's token against this
# cluster's API with its own service account (system:auth-delegator, from the chart).
# Written on every run, so a fresh vault and a running one end the same.
root_token=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["root_token"])' "$INIT_FILE")
kubectl --context "$SECRETS_CONTEXT" -n secrets-system exec openbao-0 -- \
  env BAO_TOKEN="$root_token" BAO_SKIP_VERIFY=true bao write auth/kubernetes/config \
  kubernetes_host=https://kubernetes.default.svc:443 >/dev/null
unset root_token
hf --selector name=openbao-snapshot-agent sync

# openbao-init follows the commit deployed, not only a fresh vault: what it provisions (the
# cells' delivery identity among it) comes from the values. Every step of its script is
# idempotent. The keys of each cluster's JWT mount come at the end (#1094).
#
# Its Job is a post-upgrade hook and a sync always upgrades, so it ran and was waited for on
# every deploy, about 37 s, for commits that changed nothing it renders (#1856). It runs when
# what the release renders differs from what its last good run rendered, recorded in the
# ConfigMap openbao-init-input, or when the release is not deployed (a failed hook leaves it
# failed). A rebuild makes the cluster again, without the record, so it runs. A vault the
# bootstrap above initialised was provisioned by the bootstrap's own sync of openbao-init;
# a failure there leaves the release failed, and it runs here again.
init_input=$(hf --selector name=openbao-init template --skip-deps | sha256sum | cut -d' ' -f1)
init_recorded=$(sk get configmap openbao-init-input --ignore-not-found -o 'jsonpath={.data.digest}')
init_status=$(helm --kube-context "$SECRETS_CONTEXT" -n secrets-system status openbao-init -o json 2>/dev/null | jq -r '.info.status // ""' || true)
if [[ "$init_status" == deployed && "$init_recorded" == "$init_input" ]]; then
  log "openbao-init renders what its last run did (${init_input:0:12}) and is deployed; its Job is not run again"
else
  log "openbao-init: running its Job (release ${init_status:-not installed}, rendered ${init_input:0:12}, last run ${init_recorded:0:12})"
  hf --selector name=openbao-init sync
  sk create configmap openbao-init-input --from-literal=digest="$init_input" --dry-run=client -o yaml | sk apply -f - >/dev/null
fi

# The secrets cluster's worker nodes; the control-plane node of the emulator's kind
# cluster is no node of an EKS cluster and is left out.
mapfile -t node_ips < <(kubectl --context "$SECRETS_CONTEXT" get nodes \
  -l '!node-role.kubernetes.io/control-plane' \
  -o 'jsonpath={range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}')
[[ ${#node_ips[@]} -gt 0 ]] || { log "the secrets cluster has no worker node"; exit 1; }
endpoints=""
for ip in "${node_ips[@]}"; do
  endpoints+="  - addresses: [\"$ip\"]"$'\n'"    conditions: {ready: true}"$'\n'
done
kubectl --context "$CORE_CONTEXT" apply -f - <<EOF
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
    loop-runtime.dev/points-at: "OpenBao on the secrets cluster (infra/staging/openbao.sh)"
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
log "core secrets-system/openbao points at ${node_ips[*]}:$NODE_PORT"

# Last, so a cell that does not answer fails the deploy with core already at OpenBao's
# addresses: the keys and issuer of every JWT mount openbao-init made, and each cell's way to
# OpenBao (infra/staging/cell-identity.sh).
bash infra/staging/cell-identity.sh
