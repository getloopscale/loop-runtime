#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# network-check.sh
#
# Opens the paths between preprod's clusters that nothing else reports when they are shut, each
# from a pod of the cluster that uses it. Security groups, load balancers, node ports and
# NetworkPolicies are all on the way.
#
#   secrets to Loki                the audit trail of OpenBao; a Promtail that cannot push only logs it
#   secrets to the metrics store   its alerts
#   core to OpenBao                loop-runtime-api's secrets
#   cell-0, cell-1 to OpenBao      must be shut: the cells' nodes run tenant workloads
#
# sync.sh runs it at the end of the platform phase. Names every path that is not as above.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

IMAGE="mirror.gcr.io/library/busybox:1.37@sha256:adfef5f4800c15bc6e1abf1ea2c6545cf9b4584b28d35014f5b9cd9569b17cdb"
ATTEMPTS="${NETWORK_CHECK_ATTEMPTS:-12}"
PAUSE_SECONDS="${NETWORK_CHECK_PAUSE_SECONDS:-10}"
NODE_PORT="${OPENBAO_NODE_PORT:-30200}"

log() { printf 'network-check: %s\n' "$*" >&2; }

POD_POLLS="${NETWORK_CHECK_POD_POLLS:-75}"
POD_POLL_SECONDS="${NETWORK_CHECK_POD_POLL_SECONDS:-2}"

# probe <context> <command>: "open" or "closed", from the exit code of a pod that runs the
# command. Nothing for a pod that did not end, which says nothing about the path. The verdict is
# not read from an attach: a pod that ends first leaves kubectl streaming its logs, twice (#648).
probe() {
  local name="network-check-$RANDOM$RANDOM" code="" poll
  kubectl --context "$1" -n default run "$name" --restart=Never --image="$IMAGE" \
    --command -- sh -c "if $2 >/dev/null 2>&1; then exit 0; else exit 1; fi" >/dev/null 2>&1 || return 0
  for (( poll = 1; poll <= POD_POLLS; poll++ )); do
    code="$(kubectl --context "$1" -n default get pod "$name" \
      -o 'jsonpath={.status.containerStatuses[0].state.terminated.exitCode}' 2>/dev/null || true)"
    [[ -z "$code" ]] || break
    (( poll == POD_POLLS )) || sleep "$POD_POLL_SECONDS"
  done
  kubectl --context "$1" -n default delete pod "$name" --wait=false --ignore-not-found >/dev/null 2>&1 || true
  case "$code" in
    0) printf open ;;
    1) printf closed ;;
  esac
}

failures=0
# expect <open|closed> <what> <context> <command>: a path that must be open gets time to open.
expect() {
  local want="$1" what="$2" got="" attempt
  for (( attempt = 1; attempt <= ATTEMPTS; attempt++ )); do
    got="$(probe "$3" "$4")"
    [[ "$got" != "$want" ]] || { log "$what: $got"; return 0; }
    [[ "$got" != open ]] || break
    (( attempt == ATTEMPTS )) || sleep "$PAUSE_SECONDS"
  done
  log "$what: ${got:-the probe did not run}, want $want"
  failures=$((failures + 1))
}

addresses="$(bash infra/staging/monitoring-addresses.sh loki --wait 60; bash infra/staging/monitoring-addresses.sh metrics-store --wait 60)"
eval "$addresses"
node="$(kubectl --context secrets get nodes -o 'jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
[[ -n "$node" ]] || { log "the secrets cluster has no node"; exit 1; }

expect open "secrets to Loki" secrets "wget -q -T 10 -O- http://$LOOP_RUNTIME_LOKI_ALB_DNS_NAME/ready"
# The load balancer routes only the write path, which takes a POST: the store answers 405 to a
# GET, and the load balancer itself would answer 404 or 503.
expect open "secrets to the metrics store" secrets \
  "wget -S -T 10 -O- http://$LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME/api/v1/write 2>&1 | grep -q ' 405 '"
expect open "core to OpenBao" core "nc -z -w 10 openbao.secrets-system.svc.cluster.local 8200"
for cell in cell-0 cell-1; do
  expect closed "$cell to OpenBao" "$cell" "nc -z -w 5 $node $NODE_PORT"
done

(( failures == 0 )) || { log "$failures paths are not as designed"; exit 1; }
