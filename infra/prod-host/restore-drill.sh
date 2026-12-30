#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# restore-drill.sh, run as root on the single host production's machine (prod-host,
# getloopscale/loop-runtime#1910). Proves that platform-postgres recovers from what it
# archives to the production bucket, with `loop-runtime-ops drill postgres-restore`
# (cmd/loop-runtime-ops/internal/drill/postgresrestore) in a Job: the image is the
# loopruntime-ops pin of infra/helmfile/environments/prod-host.yaml, and it reaches the API
# with a service account this script creates for the run and removes after it.
#
#   restore-drill.sh run
#       Counts the marker rows written before the latest base backup started, writes a new
#       marker, waits for its WAL to be archived, recovers platform-postgres-restore-drill
#       from the bucket and checks the rows, the marker and the tables. The recovered
#       cluster has no plugins and no backup section: it reads the bucket and writes nothing
#       to it. The log, with the RTO the drill measured, goes to
#       /var/log/loopscale-prod/restore-drill-<time>.log; the RTO line is printed too.
#   restore-drill.sh seed
#       Only writes a marker row, for a cluster whose base backups all predate every marker:
#       the next base backup holds it, and the run after that compares it.
#
# Exits non-zero when the drill fails, times out or cannot be started. The Job, its service
# account and role, and a recovered cluster an interrupted drill left are removed on every
# path. HOST_ROOT prefixes every path, for the tests.
set -euo pipefail

ROOT="${HOST_ROOT:-}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENVIRONMENT="$HERE/../helmfile/environments/prod-host.yaml"
if [[ -n $ROOT ]]; then
  ENVIRONMENT="${RESTORE_DRILL_ENVIRONMENT:-$ENVIRONMENT}"
fi
NAMESPACE=loop-runtime-data-plane
CLUSTER=platform-postgres
NAME=loopscale-prod-restore-drill
LOGS="$ROOT/var/log/loopscale-prod"
DEADLINE_SECONDS="${RESTORE_DRILL_DEADLINE_SECONDS:-3600}"
POLL_SECONDS="${RESTORE_DRILL_POLL_SECONDS:-10}"
# How long past the Job's own deadline the script waits for the Job to report it.
GRACE_SECONDS="${RESTORE_DRILL_GRACE_SECONDS:-60}"
KUBECTL=(k3s kubectl --kubeconfig "$ROOT/etc/rancher/k3s/k3s.yaml" -n "$NAMESPACE")

log() { printf '%s restore-drill.sh: %s\n' "$(date -u +%FT%TZ)" "$*" >&2; }
fail() { log "error: $*"; exit 1; }
[[ $EUID -eq 0 || -n $ROOT ]] || fail "run as root"

mode="${1:-}"
case "$mode" in
  run) extra_args='"--require-control", ' ;;
  seed) extra_args='"--seed-control", ' ;;
  *) fail "usage: restore-drill.sh run|seed" ;;
esac

# The pin, by digest, of the image the pipeline published (TestProdHostPinsItsImagesByDigest).
registry=$(sed -n 's/^  registry: "\(.*\)"$/\1/p' "$ENVIRONMENT" | head -n1)
tag=$(sed -n 's/^    loopruntime-ops: "\(.*\)"$/\1/p' "$ENVIRONMENT")
[[ -n $registry && $tag == *@sha256:* ]] || fail "$ENVIRONMENT pins no loopruntime-ops image by digest"
image="${registry%/}/loopruntime-ops:$tag"

cleanup() {
  "${KUBECTL[@]}" delete job "$NAME" --ignore-not-found --wait=true --cascade=foreground --timeout=120s >/dev/null 2>&1 ||
    log "warning: could not remove job $NAME"
  "${KUBECTL[@]}" delete rolebinding,role,serviceaccount "$NAME" --ignore-not-found >/dev/null 2>&1 ||
    log "warning: could not remove the service account and role $NAME"
  # The drill removes its cluster on every path it reaches; a Job killed in between cannot.
  "${KUBECTL[@]}" delete clusters.postgresql.cnpg.io "$CLUSTER-restore-drill" --ignore-not-found --wait=true --timeout=180s >/dev/null 2>&1 ||
    log "warning: could not remove $CLUSTER-restore-drill"
}
trap cleanup EXIT
cleanup

install -d -m 700 "$LOGS"
drill_log="$LOGS/restore-drill-$(date -u +%Y%m%dT%H%M%SZ).log"
install -m 600 /dev/null "$drill_log"

# What the drill may do, in this namespace only: read and recover Clusters, read Backups, and
# run psql in the database pods. It reads no Secret.
"${KUBECTL[@]}" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: ServiceAccount
metadata:
  name: $NAME
  namespace: $NAMESPACE
  labels: {app.kubernetes.io/name: $NAME}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: $NAME
  namespace: $NAMESPACE
  labels: {app.kubernetes.io/name: $NAME}
rules:
  - apiGroups: [postgresql.cnpg.io]
    resources: [clusters]
    verbs: [get, create, patch, delete]
  - apiGroups: [postgresql.cnpg.io]
    resources: [backups]
    verbs: [list]
  - apiGroups: [""]
    resources: [pods]
    verbs: [get]
  - apiGroups: [""]
    resources: [pods/exec]
    verbs: [create, get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: $NAME
  namespace: $NAMESPACE
  labels: {app.kubernetes.io/name: $NAME}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: $NAME}
subjects:
  - {kind: ServiceAccount, name: $NAME, namespace: $NAMESPACE}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: $NAME
  namespace: $NAMESPACE
  labels: {app.kubernetes.io/name: $NAME}
spec:
  backoffLimit: 0
  activeDeadlineSeconds: $DEADLINE_SECONDS
  template:
    metadata:
      labels: {app.kubernetes.io/name: $NAME}
    spec:
      serviceAccountName: $NAME
      restartPolicy: Never
      securityContext:
        runAsNonRoot: true
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: drill
          image: $image
          args: ["drill", "postgres-restore", ${extra_args}"--kube-api", "--cluster", "$CLUSTER", "--namespace", "$NAMESPACE", "--timeout", "20m"]
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: [ALL]}
          resources:
            requests: {cpu: 10m, memory: 32Mi}
            limits: {cpu: 500m, memory: 128Mi}
EOF
log "drill $mode started with $image (log: $drill_log)"

start=$SECONDS
state=""
while ((SECONDS - start < DEADLINE_SECONDS + GRACE_SECONDS)); do
  state=$("${KUBECTL[@]}" get job "$NAME" -o 'jsonpath={.status.succeeded}/{.status.failed}')
  [[ $state == 1/* || $state == */1 ]] && break
  sleep "$POLL_SECONDS"
done
"${KUBECTL[@]}" logs "job/$NAME" >"$drill_log" 2>&1 || log "warning: could not read the logs of job $NAME"

if [[ $state != 1/* ]]; then
  fail "the drill did not succeed (job status succeeded/failed = '$state'); see $drill_log"
fi
grep -F '] RTO ' "$drill_log" || grep -F 'wrote control row' "$drill_log" || true
log "drill $mode succeeded; see $drill_log"
