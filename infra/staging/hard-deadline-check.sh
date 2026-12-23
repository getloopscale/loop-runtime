#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# hard-deadline-check.sh: provokes a wedged build on staging and checks that the build
# reaper fails it at the hard deadline (#464). Run it by hand on the staging host, from a
# checkout of the commit under test; validate.sh does not run it, because it takes the
# hard deadline (twice BUILD_RUNNING_TIMEOUT, 60 minutes on staging) plus a few minutes.
#
# Argo can lose the result of a step and then report the workflow Running for good. The
# check stands in for that by suspending the build's workflow: a suspended workflow stays
# Running and starts no new step, which is what the reaper sees in the real case.
#
# One run, as the validation identity (the token the journeys use):
#   1. creates the project screens-hdl-<HHMM>, uploads the env-probe fixture and submits a
#      build, then suspends its workflow as soon as it is Running;
#   2. expects a second build to the same environment to be refused with 409
#      DEPLOY_IN_PROGRESS;
#   3. expects the build to end FAILED with the hard deadline reason, no earlier than the
#      hard deadline, and the reaper's line in Loki;
#   4. expects the workflow to carry shutdown: Stop and no pod of it to be left running;
#   5. expects the next build on the same environment to be accepted and to succeed.
# Each failed expectation is printed and the exit code is 1. A refusal to start exits 3.
#
# Cleanup runs on every exit: the suspended workflow is resumed with shutdown: Stop so it
# ends, the project is deleted through the API and the workflows of the run are deleted.
#
# It refuses to start while the staging deploy or its validation runs, while the host load is above
# HARD_DEADLINE_MAX_LOAD (default 8), or while a journey holds the journey lock
# (HARD_DEADLINE_LOCK, default /root/journey.lock), which it holds until it exits.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLOUD_URL="${LOOP_RUNTIME_DOGFOOD_CLOUD_URL:-https://cloud.staging.getloopscale.com}"
JWT_PATH="${LOOP_RUNTIME_DOGFOOD_JWT_PATH:-/var/lib/loop-runtime-staging/deploy/validate/jwt}"
export KUBECONFIG="${KUBECONFIG:-/var/lib/loop-runtime-staging/kubeconfig}"
LOCK="${HARD_DEADLINE_LOCK:-/root/journey.lock}"
LOADAVG="${HARD_DEADLINE_LOADAVG:-/proc/loadavg}"
MAX_LOAD="${HARD_DEADLINE_MAX_LOAD:-8}"
DEPLOY_UNIT=loop-runtime-staging-deploy.service
VALIDATE_UNIT=loop-runtime-staging-validate.service
LOKI_PORT="${HARD_DEADLINE_LOKI_PORT:-13100}"
FIXTURE="$ROOT/infra/tests/livetest/dogfood/fixtures/env-probe"
ENVIRONMENT=production
ARGO_NS=argo

log() { echo "$(date -u +%FT%TZ) hard-deadline-check: $*"; }
refuse() { echo "hard-deadline-check: refusing to start: $*" >&2; exit 3; }
fail() { echo "hard-deadline-check: FAILED: $*" >&2; exit 1; }

# --- preconditions: nothing below this block runs when one of them refuses ------------
exec {lock_fd}>>"$LOCK"
flock -n "$lock_fd" || refuse "a journey holds the journey lock $LOCK"
for unit in "$DEPLOY_UNIT" "$VALIDATE_UNIT"; do
  unit_state=$(systemctl is-active "$unit" || true)
  case "$unit_state" in
    inactive|failed) ;;
    *) refuse "$unit is $unit_state" ;;
  esac
done
load=$(cut -d' ' -f1 "$LOADAVG")
if awk -v l="$load" -v m="$MAX_LOAD" 'BEGIN { exit !(l > m) }'; then
  refuse "the host load is $load, above $MAX_LOAD"
fi
[[ -r "$JWT_PATH" ]] || refuse "no token at $JWT_PATH (validate.sh seeds it)"

# --- run state, read by the cleanup ---------------------------------------------------
WORK=$(mktemp -d)
chmod 700 "$WORK"
PROJECT="" PROJECT_CREATED="" WF1="" BUILD1_HEX="" BUILD2_HEX="" LOKI_PID=""

cleanup() {
  local code=$? problems=0
  if [[ -n "$LOKI_PID" ]]; then kill "$LOKI_PID" 2>/dev/null || true; fi
  if [[ -n "$WF1" ]] && kubectl --context build -n "$ARGO_NS" get wf "$WF1" >/dev/null 2>&1; then
    # A suspended workflow ignores shutdown: Stop until it is resumed.
    kubectl --context build -n "$ARGO_NS" patch wf "$WF1" --type merge \
      -p '{"spec":{"shutdown":"Stop","suspend":null}}' >/dev/null || problems=1
    for _ in $(seq 1 24); do
      phase=$(kubectl --context build -n "$ARGO_NS" get wf "$WF1" -o jsonpath='{.status.phase}' 2>/dev/null || true)
      [[ "$phase" != Running && "$phase" != Pending ]] && break
      sleep 5
    done
    log "cleanup: workflow $WF1 resumed under shutdown Stop, phase ${phase:-gone}"
  fi
  if [[ -n "$PROJECT_CREATED" ]]; then
    status=$(api DELETE "/api/v1/projects/$PROJECT" || true)
    log "cleanup: DELETE project $PROJECT answered $status"
    [[ "$status" == 200 || "$status" == 202 || "$status" == 204 || "$status" == 404 ]] || problems=1
  fi
  for hex in $BUILD1_HEX $BUILD2_HEX; do
    for wf in $(kubectl --context build -n "$ARGO_NS" get wf -o name 2>/dev/null | grep -- "$hex" || true); do
      kubectl --context build -n "$ARGO_NS" delete "$wf" --wait=true >/dev/null || problems=1
      log "cleanup: deleted $wf"
    done
  done
  rm -rf "$WORK"
  if (( code == 0 && problems != 0 )); then
    echo "hard-deadline-check: FAILED: the cleanup did not finish, see above" >&2
    code=1
  fi
  exit "$code"
}
trap cleanup EXIT

printf 'Authorization: Bearer %s\n' "$(cat "$JWT_PATH")" >"$WORK/auth"

# api <method> <path> [curl args...]: calls the engine through the cloud service's /engine
# proxy, the path the journeys use; prints the HTTP status, the body goes to $WORK/answer.
api() {
  local method=$1 path=$2
  shift 2
  curl -sS -o "$WORK/answer" -w '%{http_code}' -X "$method" -H @"$WORK/auth" \
    -H "Idempotency-Key: $(cat /proc/sys/kernel/random/uuid)" "$@" "$CLOUD_URL/engine$path"
}

answer() { head -c 400 "$WORK/answer"; }

# submit_build: uploads the fixture as the project's source and submits a build of it.
# Sets SUBMIT_STATUS and leaves the answer in $WORK/answer.
submit_build() {
  rm -rf "$WORK/src"
  cp -r "$FIXTURE" "$WORK/src"
  jq --arg p "$PROJECT" '.project = $p' "$FIXTURE/.loopzero/services.json" >"$WORK/src/.loopzero/services.json"
  tar -C "$WORK/src" -czf "$WORK/bundle.tar.gz" .
  local status
  status=$(api POST /api/v1/source/upload \
    -F "services_json=@$WORK/src/.loopzero/services.json;type=application/json;filename=services.json" \
    -F "bundle=@$WORK/bundle.tar.gz;type=application/octet-stream;filename=bundle.tar.gz")
  [[ "$status" == 200 || "$status" == 201 ]] || fail "source upload answered $status: $(answer)"
  local source_id
  source_id=$(bash "$(dirname "$0")/upload-source-id.sh" "$WORK/answer")
  SUBMIT_STATUS=$(api POST /api/v1/builds -H 'Content-Type: application/json' -d "$(jq -cn \
    --arg p "$PROJECT" --arg e "$ENVIRONMENT" --arg s "$source_id" \
    '{project_id: $p, environment: $e, commit_sha: $s,
      apps: [{name: "app", type: "server", runtime: "node", port: 3000, start: "node server.js"}]}')")
}

# seconds <Go duration>: whole hours, minutes and seconds, such as 30m or 1h30m.
seconds() {
  local rest=$1 total=0
  [[ "$rest" =~ ^([0-9]+h)?([0-9]+m)?([0-9]+s)?$ && -n "$rest" ]] || fail "cannot read the duration $1"
  [[ -n "${BASH_REMATCH[1]}" ]] && total=$(( total + ${BASH_REMATCH[1]%h} * 3600 ))
  [[ -n "${BASH_REMATCH[2]}" ]] && total=$(( total + ${BASH_REMATCH[2]%m} * 60 ))
  [[ -n "${BASH_REMATCH[3]}" ]] && total=$(( total + ${BASH_REMATCH[3]%s} ))
  echo "$total"
}

build_field() { jq -r ".$1 // empty" "$WORK/answer"; }

# --- 0. the hard deadline staging runs with --------------------------------------------
running_timeout=$(kubectl --context core -n loop-runtime-system get configmap loop-runtime-api \
  -o jsonpath='{.data.BUILD_RUNNING_TIMEOUT}')
HARD_DEADLINE=$(( 2 * $(seconds "${running_timeout:-30m}") ))
log "BUILD_RUNNING_TIMEOUT ${running_timeout:-30m (default)}, hard deadline ${HARD_DEADLINE}s; load $load"

# --- 1. a build whose workflow never ends -----------------------------------------------
PROJECT="screens-hdl-$(date -u +%H%M)"
status=$(api POST /api/v1/projects -H 'Content-Type: application/json' -d "{\"name\":\"$PROJECT\"}")
[[ "$status" == 200 || "$status" == 201 ]] || fail "creating the project $PROJECT answered $status: $(answer)"
PROJECT_CREATED=1
log "project $PROJECT created"

submit_build
[[ "$SUBMIT_STATUS" == 202 ]] || fail "the first build was not accepted: $SUBMIT_STATUS $(answer)"
BUILD1=$(build_field build_id)
BUILD1_HEX=${BUILD1#build-}
log "build $BUILD1 submitted"

for _ in $(seq 1 120); do
  WF1=$(kubectl --context build -n "$ARGO_NS" get wf -o json \
    | jq -r --arg h "$BUILD1_HEX" '.items[] | select((.metadata.name | contains($h)) and .status.phase == "Running") | .metadata.name' \
    | head -1)
  [[ -n "$WF1" ]] && break
  sleep 2
done
[[ -n "$WF1" ]] || fail "no Running workflow for $BUILD1 within 4 minutes"
kubectl --context build -n "$ARGO_NS" patch wf "$WF1" --type merge -p '{"spec":{"suspend":true}}' >/dev/null
log "workflow $WF1 suspended"

# --- 2. the environment is held while the build runs -------------------------------------
sleep 60
submit_build
[[ "$SUBMIT_STATUS" == 409 && "$(build_field code)" == DEPLOY_IN_PROGRESS ]] \
  || fail "a second build during the first was not refused with 409 DEPLOY_IN_PROGRESS: $SUBMIT_STATUS $(answer)"
log "a second build was refused with 409 DEPLOY_IN_PROGRESS"

# --- 3. the reaper fails the build at the hard deadline -----------------------------------
give_up=$(( $(date +%s) + HARD_DEADLINE + 300 ))
build_status=""
while (( $(date +%s) < give_up )); do
  status=$(api GET "/api/v1/builds/$BUILD1")
  [[ "$status" == 200 ]] && build_status=$(build_field status)
  case "$build_status" in FAILED|SUCCEEDED|CANCELLED) break ;; esac
  sleep 60
done
[[ "$build_status" == FAILED ]] || fail "build $BUILD1 is ${build_status:-unknown} past the hard deadline: $(answer)"
build_error=$(build_field error)
duration=$(build_field duration_seconds)
[[ "$build_error" == *"its workflow never reported an end"* ]] \
  || fail "build $BUILD1 failed with another reason: $build_error"
(( ${duration:-0} >= HARD_DEADLINE )) || fail "build $BUILD1 was reaped after ${duration}s, before the hard deadline of ${HARD_DEADLINE}s"
log "build $BUILD1 FAILED after ${duration}s: $build_error"

kubectl --context build -n monitoring port-forward svc/loki "$LOKI_PORT:3100" >/dev/null 2>&1 &
LOKI_PID=$!
sleep 5
lines=$(curl -sS -G -H 'X-Scope-OrgID: platform' \
  --data-urlencode "query={namespace=\"loop-runtime-system\"} |= \"past the hard deadline\" |= \"$BUILD1\"" \
  --data-urlencode since=30m --data-urlencode limit=5 \
  "http://127.0.0.1:$LOKI_PORT/loki/api/v1/query_range" | jq -r '.data.result[].values[][1]')
[[ -n "$lines" ]] || fail "Loki has no hard deadline line of the reaper for $BUILD1"
log "Loki: $(head -1 <<<"$lines")"

# --- 4. the workflow is stopped and none of its pods runs --------------------------------
shutdown=""
for _ in $(seq 1 12); do
  shutdown=$(kubectl --context build -n "$ARGO_NS" get wf "$WF1" -o jsonpath='{.spec.shutdown}')
  [[ "$shutdown" == Stop ]] && break
  sleep 5
done
[[ "$shutdown" == Stop ]] || fail "workflow $WF1 has shutdown '${shutdown}', want Stop"
running_pods=$(kubectl --context build -n "$ARGO_NS" get pods -l "workflows.argoproj.io/workflow=$WF1" -o json \
  | jq -r '[.items[] | select(.status.phase == "Running" or .status.phase == "Pending") | .metadata.name] | join(" ")')
[[ -z "$running_pods" ]] || fail "pods of $WF1 still run: $running_pods"
log "workflow $WF1 has shutdown Stop and no running pod"

# --- 5. the environment takes the next build ---------------------------------------------
submit_build
[[ "$SUBMIT_STATUS" == 202 ]] || fail "the build after the reap was not accepted: $SUBMIT_STATUS $(answer)"
BUILD2=$(build_field build_id)
BUILD2_HEX=${BUILD2#build-}
give_up=$(( $(date +%s) + 1200 ))
build_status=""
while (( $(date +%s) < give_up )); do
  status=$(api GET "/api/v1/builds/$BUILD2")
  [[ "$status" == 200 ]] && build_status=$(build_field status)
  case "$build_status" in FAILED|SUCCEEDED|CANCELLED) break ;; esac
  sleep 20
done
[[ "$build_status" == SUCCEEDED ]] || fail "build $BUILD2 after the reap ended ${build_status:-unknown}: $(answer)"
log "build $BUILD2 after the reap SUCCEEDED; the hard deadline held"
