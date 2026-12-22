#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# run-own-job.sh <context> <namespace> <image> < job.yaml
#
# Runs the Job manifest read on stdin as a Job of this run alone and waits for it. The Job
# gets a name no other run uses (the manifest's name, the time and a random suffix) and is
# created, never applied, so a Job of that name is never taken over. It is then read back
# by the UID its creation returned and the image it runs: a run never takes the result of
# another Job, or of the same name with another image, for its own. While a Job with the
# manifest's app.kubernetes.io/component label is active in the namespace, the run refuses
# to start, so two runs that change the same thing do not overlap. The Job is deleted when
# it completes; one that failed or never finished is left for its logs and expires through
# its own ttlSecondsAfterFinished.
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

job="$base-$(date +%s)-$(od -An -N4 -tx4 /dev/urandom | tr -d ' \n')"
uid=$(JOB="$job" yq '.metadata.name = strenv(JOB)' <<<"$manifest" \
  | kubectl --context "$context" -n "$namespace" create -f - -o jsonpath='{.metadata.uid}')
[[ -n "$uid" ]] || fail "creating the Job $job returned no UID"
log "running $image on $context as the Job $namespace/$job ($uid)"

for (( attempt = 1; attempt <= attempts; attempt++ )); do
  read -r seen_uid seen_image state <<<"$(kubectl --context "$context" -n "$namespace" get job "$job" \
    -o jsonpath='{.metadata.uid} {.spec.template.spec.containers[0].image} {.status.conditions[?(@.status=="True")].type}')"
  [[ "$seen_uid" == "$uid" ]] || fail "the Job $job is now ${seen_uid:-gone}, not the $uid this run created"
  [[ "$seen_image" == "$image" ]] || fail "the Job $job runs $seen_image, not $image"
  case " $state " in
    *" Complete "*)
      kubectl --context "$context" -n "$namespace" delete job "$job" --ignore-not-found >/dev/null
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
