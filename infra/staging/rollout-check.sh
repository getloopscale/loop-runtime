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
set -euo pipefail

TIMEOUT_SECONDS="${ROLLOUT_CHECK_TIMEOUT_SECONDS:-300}"
[[ $# -gt 0 ]] || { echo "usage: rollout-check.sh <context>..." >&2; exit 2; }
[[ "$TIMEOUT_SECONDS" =~ ^[0-9]+$ ]] || { echo "rollout-check: ROLLOUT_CHECK_TIMEOUT_SECONDS is not a number of seconds: $TIMEOUT_SECONDS" >&2; exit 2; }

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

for ctx in "$@"; do
  deployments=$(kubectl --context "$ctx" get deployments -A -o json) \
    || { echo "rollout-check: could not list the Deployments of $ctx" >&2; exit 1; }
  while IFS= read -r deploy; do
    [[ -n "$deploy" ]] || continue
    ns=$(jq -r '.metadata.namespace' <<<"$deploy")
    name=$(jq -r '.metadata.name' <<<"$deploy")
    remaining=$(( deadline - $(date +%s) ))
    (( remaining >= 1 )) || remaining=1
    if ! kubectl --context "$ctx" -n "$ns" rollout status "deployment/$name" --timeout="${remaining}s" >/dev/null; then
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
