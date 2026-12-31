# shellcheck shell=bash
# shellcheck disable=SC2034 # validate.sh reads these
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# What infra/validate/validate.sh runs against on staging. It runs on the staging host, after
# every deploy.
STATE_DIR="${DEPLOY_STATE_DIR:-/var/lib/loop-runtime-staging/deploy}"
TOKEN_FILE="${DEPLOY_STATUS_TOKEN_FILE:-/etc/loop-runtime-staging/github-status-token}"
STATUS_URL_BASE="${DEPLOY_STATUS_URL_BASE:-https://staging.getloopscale.com}"
REPORT=commit-status
LOG_PLACE="its validate log on the staging host"
KUBECONFIG_FILE="${VALIDATE_KUBECONFIG:-/var/lib/loop-runtime-staging/kubeconfig}"
EMULATOR_DIR="${VALIDATE_EMULATOR_DIR:-/var/lib/aws-emulator/.aws/emulator/9597}"

# Every journey runs on staging.
LEFT_OUT=()
ONLY_JOURNEY=""

# The staging host runs out of memory when every group starts its first deploy at once: on
# e7ac663 the load reached 66 on 8 cores a minute after seven groups started, and on b3a890a
# the API and Kratos answered 502 and 504 until the journeys failed. Four at a time were
# still too many: on 8ae53b5 the load reached 95, available memory fell to 1.1 GB and 13
# specs failed on 502 answers. Two at a time held. Without a count, on 915a7b197 all 13 groups
# and the screen pass ran at once, the load stayed at 36 to 42, the aws-emulator that serves the
# ELB and the API's nonce store fell behind, and 9 specs and 4 screens failed on 502 and 503
# answers (#1948). So two run at a time at most, and the second also waits 30 seconds after the
# first started and until the share of the last 10 seconds in which some task stalled is at most
# 60% for CPU and 5% for memory (infra/staging/journey-groups.sh).
JOURNEY_GROUPS_MAX_PARALLEL=2
JOURNEY_GROUPS_PRESSURE_DIR=/proc/pressure
JOURNEY_GROUPS_MAX_CPU_PRESSURE=60
JOURNEY_GROUPS_MAX_MEMORY_PRESSURE=5
JOURNEY_GROUPS_START_GAP=30
# Groups beyond these two may run only while infra/staging/host2-gate.sh check lets them in: their
# builds and apps land on the zone host's nodes, and that machine also runs production, so the gate
# reads its pressure and production's latency, cordons the zone's nodes and at last drains their
# builds when production could feel it. JOURNEY_GROUPS_MAX_PARALLEL above 2 turns it on.
JOURNEY_GROUPS_BASE_PARALLEL=2
JOURNEY_GROUPS_EXTRA_ADMIT_CMD="bash $(dirname "${BASH_SOURCE[0]}")/../../staging/host2-gate.sh check"
# The round's budget counts two groups at a time (journey-plan.sh budget), as many as run at
# once.
JOURNEY_PLAN_PLACES=2
# How long each group takes here, by measured rounds: the groups run longest first by it, and the
# round's budget, the time limit of loop-runtime-staging-validate.service, comes from it
# (infra/staging/journey-plan.sh, #1123).
JOURNEY_DURATIONS=staging-journey-durations.json
# A round after a deploy runs the journey groups the paths changed since the last green round
# can reach, by infra/validate/journey-impact.json (journey-impact.sh), and posts which ones in
# staging/validate. Every group runs when no green round is recorded, when a changed path
# reaches all of them, when $STATE_DIR/validate/impact/full-requested exists, and when the last
# full round started FULL_EVERY_SECONDS ago or more; a full round posts staging/validate-full
# too. A full round held the platform lock for about an hour while the groups ran two at a
# time, so it runs every three hours until the builds are faster.
JOURNEY_IMPACT=journey-impact.json
FULL_EVERY_SECONDS=10800
# The screen pass runs three browsers, one console pillar each at a time
# (infra/staging/screens/screens.spec.mjs): it ran one, and took 7 minutes for 78 screens.
SCREENS_WORKERS=3
# The screen pass runs on the Docker of the zone host of SCREENS_DOCKER_ZONE, as
# SCREENS_DOCKER_HOSTS_FILE records it (infra/staging/zone-host), so its browser takes no CPU
# from this host, which runs the platform. Empty runs it on this host's Docker.
SCREENS_DOCKER_ZONE="${VALIDATE_SCREENS_DOCKER_ZONE-us-east-1c}"
SCREENS_DOCKER_HOSTS_FILE="${VALIDATE_SCREENS_DOCKER_HOSTS_FILE:-/etc/loop-runtime-staging/zone-docker-hosts.json}"
# The host also runs the whole platform. Every 5xx the screen pass met came with memory and
# IO stalls, never with the load alone. On 2026-12-23, 6 runs passed at loads up to 12.9 and
# 539c0e65b was refused at 14.5, all with IO pressure at or below 2.22% over five minutes, while
# the 23 saturated windows and 2 passes with 5xx of 2026-12-19 to 2026-12-23 never dropped
# below 6%. Measured as node-exporter's stall counters over five minutes, standing in for the
# kernel's avg300 (#1113). The pass waits for both to be below these, in percent of the last
# five minutes (host-pressure.sh).
SCREENS_MAX_MEMORY_PRESSURE=2
SCREENS_MAX_IO_PRESSURE=5

IDENTITY=staging-validate
# The account people sign in to the staging console with. The rebuild empties Kratos, so
# every run seeds it from the password file on the host, which only root reads (#706).
LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_EMAIL="${LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_EMAIL:-admin@getloopscale.com}"
LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE="${LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE:-/etc/loop-runtime-staging/staging-admin-password}"
LOOP_RUNTIME_DOGFOOD_CLOUD_URL="${LOOP_RUNTIME_DOGFOOD_CLOUD_URL:-https://cloud.staging.getloopscale.com}"
LOOP_RUNTIME_DOGFOOD_APP_URL="${LOOP_RUNTIME_DOGFOOD_APP_URL:-https://app.staging.getloopscale.com}"
LOOP_RUNTIME_DOGFOOD_AUTH_URL="${LOOP_RUNTIME_DOGFOOD_AUTH_URL:-https://auth.staging.getloopscale.com}"
LOOP_RUNTIME_DOGFOOD_MCP_URL="${LOOP_RUNTIME_DOGFOOD_MCP_URL:-https://mcp.staging.getloopscale.com/mcp}"
LOOP_RUNTIME_DOGFOOD_DEEP_HEALTH_URL="${LOOP_RUNTIME_DOGFOOD_DEEP_HEALTH_URL:-https://api.staging.getloopscale.com/api/v1/health/deep}"
# The Prometheus every staging cluster writes to (infra/staging/metrics-store), through the
# host's WireGuard.
LOOP_RUNTIME_DOGFOOD_METRICS_STORE_URL="${LOOP_RUNTIME_DOGFOOD_METRICS_STORE_URL:-http://10.77.0.1:9090}"
METRICS_STORE_FORWARD=""
# The volumes are local-path, which the kubelet does not measure.
LOOP_RUNTIME_DOGFOOD_VOLUME_STATS=absent
# The S3 host of the edge, its bucket and the one origin it answers CORS for
# (EDGE_S3_* in taskfiles/staging.yml).
LOOP_RUNTIME_DOGFOOD_S3_HOST="${LOOP_RUNTIME_DOGFOOD_S3_HOST:-s3.staging.getloopscale.app}"
LOOP_RUNTIME_DOGFOOD_S3_BUCKET="${LOOP_RUNTIME_DOGFOOD_S3_BUCKET:-loop-runtime-staging-workspace-files-000000000000}"
LOOP_RUNTIME_DOGFOOD_S3_CORS_ORIGIN="${LOOP_RUNTIME_DOGFOOD_S3_CORS_ORIGIN:-https://app.staging.getloopscale.com}"
# The edge passes presigned object requests to the AWS emulator, which serves every API.
LOOP_RUNTIME_DOGFOOD_S3_ORIGIN=emulator-edge
# The prefix of the tenant image repositories (tenantRegistry.repositoryPrefix in
# infra/helmfile/environments/staging.yaml). image-size-cap lists its app's repository with
# the emulator credentials kube_env exports, which this host already uses for kubectl.
LOOP_RUNTIME_DOGFOOD_TENANT_REPOSITORY_PREFIX="${LOOP_RUNTIME_DOGFOOD_TENANT_REPOSITORY_PREFIX:-loop-runtime-tenants}"
# Customer databases are reached as a customer does, at the address the console hands out.
LOOP_RUNTIME_DOGFOOD_DB_ACCESS=public
# OpenBao's init file, which infra/staging/openbao.sh writes on the host: openbao-provisioning
# acts as its root token.
LOOP_RUNTIME_DOGFOOD_OPENBAO_INIT_FILE="${OPENBAO_INIT_FILE:-/var/lib/loop-runtime-staging/openbao-init.json}"
# The metadata service, then the host, the emulator, the Docker bridge and a cluster's API.
LOOP_RUNTIME_DOGFOOD_SANDBOX_INTERNAL_ADDRS="${LOOP_RUNTIME_DOGFOOD_SANDBOX_INTERNAL_ADDRS:-169.254.169.254:80 10.40.0.1:8090 10.40.0.1:22 172.29.0.1:9597 172.17.0.1:22 172.18.0.1:6443}"
# The sandbox service runs its sandboxes as containers (infra/staging/sandbox/compose.yaml).
LOOP_RUNTIME_DOGFOOD_SANDBOX_DRIVER=container

GITHUB_APP_FILE="${VALIDATE_GITHUB_APP_FILE:-/etc/loop-runtime-staging/github-app.json}"
LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO="${LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO:-getloopscale/staging-fixture-app}"
LOOP_RUNTIME_DOGFOOD_FIXTURE_REMOTE="${LOOP_RUNTIME_DOGFOOD_FIXTURE_REMOTE:-ssh://git@github.com}"
LOOP_RUNTIME_DOGFOOD_FIXTURE_KEY_FILE="${LOOP_RUNTIME_DOGFOOD_FIXTURE_KEY_FILE:-/etc/loop-runtime-staging/fixture-deploy-key}"
LOOP_RUNTIME_DOGFOOD_FIXTURE_PREVIEW_PR="${LOOP_RUNTIME_DOGFOOD_FIXTURE_PREVIEW_PR:-1}"
LOOP_RUNTIME_DOGFOOD_STRIPE_FILE="${LOOP_RUNTIME_DOGFOOD_STRIPE_FILE:-/etc/loop-runtime-staging/stripe.json}"
# Two records of usetheo.dev are fixed and were created by hand:
#   <domain>                    CNAME  the edge (cname.staging.getloopscale.com)
#   _loopscale-verify.<domain>  CNAME  $LOOP_RUNTIME_DOGFOOD_VERIFY_RECORD in the platform zone
# The token has Zone Read and DNS Edit on the platform zone alone and works only from this
# host's addresses.
LOOP_RUNTIME_DOGFOOD_CUSTOM_DOMAIN="${LOOP_RUNTIME_DOGFOOD_CUSTOM_DOMAIN:-staging-validate.usetheo.dev}"
LOOP_RUNTIME_DOGFOOD_VERIFY_ZONE="${LOOP_RUNTIME_DOGFOOD_VERIFY_ZONE:-getloopscale.com}"
LOOP_RUNTIME_DOGFOOD_VERIFY_RECORD="${LOOP_RUNTIME_DOGFOOD_VERIFY_RECORD:-_loopscale-verify.staging-validate.staging}"
LOOP_RUNTIME_DOGFOOD_DNS_TOKEN_FILE="${LOOP_RUNTIME_DOGFOOD_DNS_TOKEN_FILE:-/etc/loop-runtime-staging/cloudflare-dns-token}"
# On staging the host's Caddy is the public edge, so the journey asks the fleet through kubectl.
LOOP_RUNTIME_DOGFOOD_EDGE_FLEET_CONTEXT="${LOOP_RUNTIME_DOGFOOD_EDGE_FLEET_CONTEXT:-core}"
CELL_CONTEXTS="${VALIDATE_CELL_CONTEXTS:-cell-0 cell-1}"
# The cells that deliver by operator, and the trust domain of their certificates:
# cellIdentity.cells and cellIdentity.trustDomain in infra/helmfile/environments/staging.yaml.
LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_CELLS="${LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_CELLS:-cell-1}"
LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_TRUST_DOMAIN="${LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_TRUST_DOMAIN:-staging.getloopscale.com}"
# Every cluster, for the policy probes journey.
CLUSTER_CONTEXTS="${VALIDATE_CLUSTER_CONTEXTS:-core build cell-0 cell-1 secrets}"
# The database entry customers' apps connect to (tenantPostgres.proxy.publicHost in
# infra/helmfile/environments/staging.yaml): the app lifecycle journey checks an app reaches it.
LOOP_RUNTIME_DOGFOOD_DATABASE_ENTRY="${LOOP_RUNTIME_DOGFOOD_DATABASE_ENTRY:-db.staging.getloopscale.app:5432}"
# Where the app lifecycle journey checks an app cannot reach the tenant pooler: Traefik
# publishes it on a node port of EDGE_FLEET_CONTEXT, an address in the host's network.
LOOP_RUNTIME_DOGFOOD_POOLER_TARGET=traefik-node-port
# The share of the plans' canary pauses the staging API renders
# (loopRuntimeCanaryPausePercent in infra/helmfile/values/staging/loop-runtime-api.yaml.gotmpl):
# the app lifecycle journey checks its canary takes these pauses.
LOOP_RUNTIME_DOGFOOD_CANARY_PAUSE_PERCENT=10

# secret_files: the files of the host that hold a secret the run reads, one per line; redact
# takes their values out of the service logs a failed round keeps.
secret_files() {
  printf '%s\n' "$TOKEN_FILE" "$GITHUB_APP_FILE" "$LOOP_RUNTIME_DOGFOOD_FIXTURE_KEY_FILE" "$LOOP_RUNTIME_DOGFOOD_STRIPE_FILE" \
    "$LOOP_RUNTIME_DOGFOOD_DNS_TOKEN_FILE" "$LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE"
}

# The host has every file already, and keeps its logs. A round refuses a platform that still runs
# an image the dev loop swapped in: the dev loop writes DEV_IMAGES_LEFT_DIR/<component>, one line
# "<image ref> <sha> <UTC time>", before it upgrades the component, and removes it only once its
# rollback succeeded, so a journey never passes on an image no commit deployed.
DEV_IMAGES_LEFT_DIR="${VALIDATE_DEV_IMAGES_LEFT_DIR:-/var/lib/loop-runtime-staging/dev-images-left}"
# It also refuses a platform whose OpenAI key OpenAI refuses: the memory, knowledge base and
# observability journeys would fail with errors that never name the key. alarm.sh raises the
# openai-key alarm, and its last line, which names the refusal, is the round's status.
ALARM_SCRIPT="${VALIDATE_ALARM_SCRIPT:-$VALIDATE_DIR/../staging/alarm.sh}"
prepare() {
  local left found="" answer
  for left in "$DEV_IMAGES_LEFT_DIR"/*; do
    [[ -f "$left" ]] || continue
    echo "dev image left on $(basename "$left"): $(head -n 1 "$left")" | tee -a "$log_file" >&2
    found=yes
  done
  [[ -z "$found" ]] || return 1
  if ! answer=$(bash "$ALARM_SCRIPT" check-openai-key 2>&1); then
    printf '%s\n' "$answer" | tee -a "$log_file" >&2
    reported=yes
    status failure "$(printf '%s\n' "$answer" | tail -n 1); see $LOG_PLACE"
    return 1
  fi
  [[ -z "$answer" ]] || printf '%s\n' "$answer" >>"$log_file"
}
finish() { :; }

# kube_env: what kubectl needs to reach the emulator's EKS clusters.
kube_env() {
  export KUBECONFIG="$KUBECONFIG_FILE" AWS_CONFIG_FILE="$EMULATOR_DIR/config" \
    AWS_SHARED_CREDENTIALS_FILE="$EMULATOR_DIR/emulator_credentials" AWS_CA_BUNDLE="$EMULATOR_DIR/ca.pem" \
    AWS_ENDPOINT_URL=https://localhost:9597 AWS_REGION=us-east-1
}

# db_conn: the address of the worker role, one field per line (host, port, user,
# password, database, sslmode), read from the cluster. It reaches psql in the
# environment, never on a command line.
db_conn() {
  local uri
  uri=$(kubectl --context core -n loop-runtime-system get secret loop-runtime-db-credentials \
    -o jsonpath='{.data.worker-uri}' | base64 -d) || return 1
  [[ -n "$uri" ]] || { echo "the secret loop-runtime-db-credentials has no worker-uri" >&2; return 1; }
  DB_URI="$uri" python3 -c '
import os
from urllib.parse import parse_qs, unquote, urlsplit
u = urlsplit(os.environ["DB_URI"])
mode = parse_qs(u.query).get("sslmode", ["prefer"])[0]
for part in (u.hostname, u.port or 5432, unquote(u.username or ""), unquote(u.password or ""), u.path.lstrip("/"), mode):
    print(part)'
}

# run_sql <psql arguments>: the SQL of standard input, on the platform's database.
run_sql() {
  local -a conn
  mapfile -t conn < <(db_conn) || return 1
  [[ ${#conn[@]} -eq 6 ]] || { echo "could not read the database address" >&2; return 1; }
  PGHOST="${conn[0]}" PGPORT="${conn[1]}" PGUSER="${conn[2]}" PGPASSWORD="${conn[3]}" PGDATABASE="${conn[4]}" \
    PGSSLMODE="${conn[5]}" PGCONNECT_TIMEOUT=10 psql --no-psqlrc -At -v ON_ERROR_STOP=1 "$@"
}
