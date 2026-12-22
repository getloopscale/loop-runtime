#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# run-own-job.sh <context> <namespace> <image> < job.yaml
#
# Runs the Job manifest read on stdin as a Job of this run alone and waits for it. The Job
# keeps the manifest's name, and that name is the lock: the API server creates one Job of a
# name, so two runs never overlap, even while the first one's Job is still pending. A run
# that finds the Job of another run refuses to start until it finishes; a finished one
# (Complete or Failed) is removed by its UID first. The Job is created, never applied, then
# read back by the UID its creation returned and the image it runs: a run never takes the
# result of another Job, or of the same name with another image, for its own. A Job of the
# manifest's app.kubernetes.io/component label still active under another name (left by an
# earlier version of this script) also refuses the run, and so does a pod of the Job's
# name that has not ended, whatever its Job's state. The Job is deleted, with its UID as
# a precondition, when it completes; one that failed or never finished is left for its logs
# until the next run or its own ttlSecondsAfterFinished.
set -euo pipefail

context=${1:?usage: run-own-job.sh <context> <namespace> <image> < job.yaml}
namespace=${2:?usage: run-own-job.sh <context> <namespace> <image> < job.yaml}
image=${3:?usage: run-own-job.sh <context> <namespace> <image> < job.yaml}
attempts=${OWN_JOB_ATTEMPTS:-72}
interval=${OWN_JOB_INTERVAL:-5}

log() { printf 'run-own-job: %s\n' "$*" >&2; }
fail() { log "$*"; exit 1; }

manifest=$(cat)
base=$(yq -r '.metadata.name // ""' <<<"$manifest")
component=$(yq -r '.metadata.labels["app.kubernetes.io/component"] // ""' <<<"$manifest")
[[ -n "$base" && -n "$component" ]] || fail "the Job manifest names no Job or no app.kubernetes.io/component"

running=$(kubectl --context "$context" -n "$namespace" get jobs -l "app.kubernetes.io/component=$component" \
  -o jsonpath='{range .items[?(@.status.active)]}{.metadata.name}{" "}{end}')
[[ -z "${running// /}" ]] || fail "a $component Job is still running in $namespace ($running); run again once it ends"

job=$base

# A pod of the Job's name that has not ended still runs the manifest's work, even
# when its Job is Failed or already removed: a pod being deleted runs until its
# grace period ends, and a Job that allows no retry is Failed meanwhile. The run
# refuses to start beside it.
alive=$(kubectl --context "$context" -n "$namespace" get pods -l "job-name=$job" -o json \
  | yq -r '[.items[] | select(.status.phase != "Succeeded" and .status.phase != "Failed") | .metadata.name] | join(" ")')
[[ -z "$alive" ]] || fail "pods of the Job $job still run in $namespace ($alive); run again once they end"

errors=$(mktemp)
trap 'rm -f "$errors"' EXIT

# create_job prints the UID of the Job it created; it fails, with the server's answer in
# $errors, when it could not.
create_job() {
  JOB="$job" yq '.metadata.name = strenv(JOB)' <<<"$manifest" \
    | kubectl --context "$context" -n "$namespace" create -f - -o jsonpath='{.metadata.uid}' 2>"$errors"
}

# delete_job_uid deletes the Job only if it still is the one of UID $1.
delete_job_uid() {
  printf '{"kind":"DeleteOptions","apiVersion":"v1","propagationPolicy":"Background","preconditions":{"uid":"%s"}}' "$1" \
    | kubectl --context "$context" delete --raw "/apis/batch/v1/namespaces/$namespace/jobs/$job" -f - >/dev/null
}

if ! uid=$(create_job); then
  grep -q AlreadyExists "$errors" || fail "creating the Job $job: $(cat "$errors")"
  read -r old_uid old_state <<<"$(kubectl --context "$context" -n "$namespace" get job "$job" \
    -o jsonpath='{.metadata.uid} {.status.conditions[?(@.status=="True")].type}')"
  case " $old_state " in
    *" Complete "* | *" Failed "*) ;;
    *) fail "the Job $namespace/$job of another run has not finished; run again once it ends" ;;
  esac
  log "removing the finished Job $job ($old_uid) of an earlier run"
  delete_job_uid "$old_uid" || fail "cannot remove the finished Job $job ($old_uid)"
  uid=$(create_job) || fail "creating the Job $job: $(cat "$errors")"
fi
[[ -n "$uid" ]] || fail "creating the Job $job returned no UID"
log "running $image on $context as the Job $namespace/$job ($uid)"

for (( attempt = 1; attempt <= attempts; attempt++ )); do
  read -r seen_uid seen_image state <<<"$(kubectl --context "$context" -n "$namespace" get job "$job" \
    -o jsonpath='{.metadata.uid} {.spec.template.spec.containers[0].image} {.status.conditions[?(@.status=="True")].type}')"
  [[ "$seen_uid" == "$uid" ]] || fail "the Job $job is now ${seen_uid:-gone}, not the $uid this run created"
  [[ "$seen_image" == "$image" ]] || fail "the Job $job runs $seen_image, not $image"
  case " $state " in
    *" Complete "*)
      delete_job_uid "$uid" || fail "the Job $job completed and could not be deleted"
      exit 0
      ;;
    *" Failed "*)
      kubectl --context "$context" -n "$namespace" logs "job/$job" --all-containers >&2 || log "the Job left no logs"
      fail "the Job $job failed"
      ;;
  esac
  sleep "$interval"
done
fail "the Job $job did not finish after $attempts polls"
