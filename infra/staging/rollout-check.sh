#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# rollout-check.sh <context>...: fails when a Deployment a Helm release owns has not
# finished its rollout on any of the given clusters, naming each one and the reason its
# pods give. `task staging:platform` runs it last, after every sync and every restart.
#
# Many releases sync with `wait: false`, because what their pods need appears later in
# the chain (a rebuild starts from empty clusters). So a pod that never starts went
# unseen: on 2026-12-10 loopprompt sat in ImagePullBackOff for about 40 minutes while
# staging/deploy and staging/validate were green (#431). By the end of the task every
# dependency exists, so every release must be ready.
#
# Only Deployments Helm installed (annotation meta.helm.sh/release-name) are checked: a
# tenant app Argo CD rolls out, or anything an operator creates, is not this deploy's.
# One deadline covers the whole pass (ROLLOUT_CHECK_TIMEOUT_SECONDS, default 300): a
# Deployment that already rolled out answers at once, and the deploy unit stops at 60
# minutes while deploy and validation take about 45.
#
# `rollout status` gives up as soon as a Deployment is marked ProgressDeadlineExceeded. On
# a cluster built from nothing the operators wait more than ten minutes for a Secret the
# bootstrap writes near the end, get that mark, and become ready a minute later (#435).
# So when `rollout status` fails, the replicas decide: the check polls the Deployment
# every ROLLOUT_CHECK_POLL_SECONDS (default 5) until every replica is updated and
# available, or the deadline passes.
set -euo pipefail

TIMEOUT_SECONDS="${ROLLOUT_CHECK_TIMEOUT_SECONDS:-300}"
POLL_SECONDS="${ROLLOUT_CHECK_POLL_SECONDS:-5}"
[[ $# -gt 0 ]] || { echo "usage: rollout-check.sh <context>..." >&2; exit 2; }
[[ "$TIMEOUT_SECONDS" =~ ^[0-9]+$ ]] || { echo "rollout-check: ROLLOUT_CHECK_TIMEOUT_SECONDS is not a number of seconds: $TIMEOUT_SECONDS" >&2; exit 2; }
[[ "$POLL_SECONDS" =~ ^[1-9][0-9]*$ ]] || { echo "rollout-check: ROLLOUT_CHECK_POLL_SECONDS is not a positive number of seconds: $POLL_SECONDS" >&2; exit 2; }

deadline=$(( $(date +%s) + TIMEOUT_SECONDS ))
failed=0

# reason <context> <deployment JSON>: why the Deployment is not ready, from the pods its
# selector matches that are not Ready (a waiting container's reason and message, an
# unschedulable pod), else from the Deployment's own failing conditions.
reason() {
  local ctx=$1 deploy=$2 ns selector pods why
  ns=$(jq -r '.metadata.namespace' <<<"$deploy")
  selector=$(jq -r '.spec.selector.matchLabels // {} | to_entries | map("\(.key)=\(.value)") | join(",")' <<<"$deploy")
  pods=$(kubectl --context "$ctx" -n "$ns" get pods -l "$selector" -o json 2>/dev/null || echo '{"items":[]}')
  why=$(jq -r '
    [.items[]
     | select(any(.status.conditions[]?; .type == "Ready" and .status == "True") | not)
     | .metadata.name as $pod
     | ([(.status.initContainerStatuses // []) + (.status.containerStatuses // [])
         | .[] | (.state.waiting // .state.terminated // empty)
         | select(.reason != null and .reason != "PodInitializing" and .reason != "ContainerCreating" and .reason != "Completed")
         | "\(.reason)" + (if (.message // "") != "" then " (\(.message))" else "" end)]
        + [.status.conditions[]? | select(.status == "False" and (.reason // "") == "Unschedulable") | "Unschedulable (\(.message // ""))"]
       ) as $reasons
     | "pod \($pod) " + (if ($reasons | length) > 0 then ($reasons | join("; ")) else (.status.phase // "not Ready") end)]
    | join("; ")' <<<"$pods")
  if [[ -z "$why" ]]; then
    why=$(jq -r '[.status.conditions[]? | select(.status == "False") | "\(.reason)" + (if (.message // "") != "" then " (\(.message))" else "" end)]
      | if length > 0 then join("; ") else "no pod and no failing condition" end' <<<"$deploy")
  fi
  printf '%s' "$why"
}

# The test of a finished rollout, on a Deployment's JSON: the controller saw its current
# generation, and every replica of it is updated and available.
ROLLED_OUT_JQ='
    (.spec.replicas // 1) as $want
    | (.status.observedGeneration // 0) >= (.metadata.generation // 0)
      and (.status.updatedReplicas // 0) == $want
      and (.status.availableReplicas // 0) == $want
      and (.status.replicas // 0) == $want'

# replicas_ready <context> <namespace> <name>: the rollout of the Deployment as it is now.
replicas_ready() {
  kubectl --context "$1" -n "$2" get deployment "$3" -o json 2>/dev/null | jq -e "$ROLLED_OUT_JQ" >/dev/null
}

# rolled_out <context> <namespace> <name>: `rollout status` until the deadline, then the
# replicas themselves when it gives up early on a progress deadline.
rolled_out() {
  local remaining
  remaining=$(( deadline - $(date +%s) ))
  (( remaining >= 1 )) || remaining=1
  kubectl --context "$1" -n "$2" rollout status "deployment/$3" --timeout="${remaining}s" >/dev/null 2>&1 && return 0
  while :; do
    replicas_ready "$1" "$2" "$3" && return 0
    (( $(date +%s) + POLL_SECONDS <= deadline )) || return 1
    sleep "$POLL_SECONDS"
  done
}

for ctx in "$@"; do
  deployments=$(kubectl --context "$ctx" get deployments -A -o json) \
    || { echo "rollout-check: could not list the Deployments of $ctx" >&2; exit 1; }
  while IFS= read -r deploy; do
    [[ -n "$deploy" ]] || continue
    ns=$(jq -r '.metadata.namespace' <<<"$deploy")
    name=$(jq -r '.metadata.name' <<<"$deploy")
    # Most Deployments finished before the check runs, and the listing already says so.
    jq -e "$ROLLED_OUT_JQ" <<<"$deploy" >/dev/null && continue
    if ! rolled_out "$ctx" "$ns" "$name"; then
      echo "rollout-check: $ctx/$ns/$name not ready: $(reason "$ctx" "$deploy")" >&2
      failed=$(( failed + 1 ))
    fi
  done < <(jq -c '.items[] | select(.metadata.annotations["meta.helm.sh/release-name"] != null)' <<<"$deployments")
done

if (( failed > 0 )); then
  echo "rollout-check: $failed Deployment(s) did not finish their rollout within ${TIMEOUT_SECONDS}s" >&2
  exit 1
fi
echo "rollout-check: every Helm Deployment rolled out on $*"
