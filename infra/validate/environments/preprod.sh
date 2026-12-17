# shellcheck shell=bash
# shellcheck disable=SC2034 # validate.sh reads these
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# What infra/validate/validate.sh runs against on preprod. It runs on a machine inside the VPC
# (getloopscale/infra-live, preprod-clusters.yml): the clusters' API is private, and the machine
# reaches nothing but HTTPS and, for db-entry, TCP 5432 of the database entry, whose names
# resolve there to its internal load balancer. It takes docker, go, helm, kubectl, jq, openssl,
# python3 with PyYAML and the AWS CLI, KUBECONFIG with the contexts of the clusters, and AWS
# credentials that may read the secrets of SECRETS.
#
# No address here can be replaced from outside, so a variable left over from a staging run
# cannot point a preprod run at staging.
#
# Once, by hand:
#   - the repository getloopscale/preprod-fixture-app, a copy of staging-fixture-app with its
#     open pull request 1 from the branch `preview`, and the App loopscale-preprod installed on it
#     and on no other repository;
#   - loop-runtime/preprod/validate-fixture-key, a deploy key that writes to that repository;
#   - loop-runtime/preprod/validate-dns-token, a Cloudflare token with Zone Read and DNS Edit on
#     usetheo.dev alone, the test zone;
#   - in usetheo.dev, preprod-validate CNAME cname.preprod.getloopscale.com, not proxied.
# VALIDATE_BILLING=only runs the billing journey and nothing else: no other journey, no screens.
# It reads the secret stripe alone, and needs preprod's Stripe test webhook enabled and no staging
# validation running, since the j13 of both environments uses one Stripe test account. Off, the
# default, runs everything else and says that billing was left out.
TEMP_DIR="${RUNNER_TEMP:-/var/tmp}"
STATE_DIR="$TEMP_DIR/validate-state"
SECRETS_DIR="${VALIDATE_SECRETS_DIR:-$TEMP_DIR/validate-secrets}"
EVIDENCE_DIR="$TEMP_DIR/validate-evidence"
SECRETS=(github-app validate-fixture-key validate-dns-token)
TOKEN_FILE="" STATUS_URL_BASE=""
REPORT=exit-code
LOG_PLACE="the validate log in the run's evidence"

# "<journey>: <why preprod cannot run it>". Every other journey of validate.sh runs, one added
# later included.
LEFT_OUT=(
  "s3-edge: tests the Caddy in front of the AWS emulator, which lets only presigned S3 requests through; on preprod the browser talks to Amazon S3, where s3-upload proves the presigned upload and download and the bucket's CORS rule"
  "console-admin: signs in as the staging console account, whose password exists only on the staging host; preprod has no console account of its own"
)
BILLING="${VALIDATE_BILLING:-off}"
ONLY_JOURNEY=""
# No nightly run on preprod yet, so no alarm for it.
ALARM="${VALIDATE_ALARM_CMD:-}"
case "$BILLING" in
  only) ONLY_JOURNEY=j13 SECRETS=(stripe) LEFT_OUT=(); echo "only billing (j13) runs: no other journey and no screen" ;;
  off) LEFT_OUT+=("j13: billing was not run: preprod's Stripe test webhook stays off outside a billing run (VALIDATE_BILLING=only)") ;;
  *) echo "VALIDATE_BILLING is $BILLING: it must be only or off" >&2; exit 2 ;;
esac

# Two, as on staging, until a run on real AWS says how many first deploys the nodes take.
JOURNEY_GROUPS_MAX_PARALLEL=2
SCREENS_MAX_HOST_LOAD="" # the machine runs no part of the platform

IDENTITY=preprod-validate
# No console account: see console-admin in LEFT_OUT.
LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_EMAIL="" LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE=""
LOOP_RUNTIME_DOGFOOD_CLOUD_URL=https://cloud.preprod.getloopscale.com
LOOP_RUNTIME_DOGFOOD_APP_URL=https://app.preprod.getloopscale.com
LOOP_RUNTIME_DOGFOOD_AUTH_URL=https://auth.preprod.getloopscale.com
LOOP_RUNTIME_DOGFOOD_MCP_URL=https://mcp.preprod.getloopscale.com/mcp
LOOP_RUNTIME_DOGFOOD_DEEP_HEALTH_URL=https://api.preprod.getloopscale.com/api/v1/health/deep
# The store runs on core, and its load balancer takes writes only.
LOOP_RUNTIME_DOGFOOD_METRICS_STORE_URL="" # set from the port-forward
METRICS_STORE_FORWARD="core monitoring svc/metrics-store 9090"
LOOP_RUNTIME_DOGFOOD_VOLUME_STATS=exported
LOOP_RUNTIME_DOGFOOD_S3_HOST=s3.us-east-1.amazonaws.com
LOOP_RUNTIME_DOGFOOD_S3_BUCKET="" LOOP_RUNTIME_DOGFOOD_S3_CORS_ORIGIN="" # only s3-edge reads them
# Customer databases are reached as a customer does, at the address the console hands out: the
# pooler presents the entry's public certificate, which a port-forward to it would not match.
LOOP_RUNTIME_DOGFOOD_DB_ACCESS=public
# The metadata service and the VPC's resolver; prepare adds the API of the sandboxes' cluster.
LOOP_RUNTIME_DOGFOOD_SANDBOX_INTERNAL_ADDRS="169.254.169.254:80 10.50.0.2:53"

GITHUB_APP_FILE="$SECRETS_DIR/github-app"
LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO=getloopscale/preprod-fixture-app
LOOP_RUNTIME_DOGFOOD_FIXTURE_REMOTE=ssh://git@ssh.github.com:443 # the machine has no way out on port 22
LOOP_RUNTIME_DOGFOOD_FIXTURE_KEY_FILE="$SECRETS_DIR/validate-fixture-key"
LOOP_RUNTIME_DOGFOOD_FIXTURE_PREVIEW_PR=1
LOOP_RUNTIME_DOGFOOD_STRIPE_FILE="$SECRETS_DIR/stripe"
LOOP_RUNTIME_DOGFOOD_CUSTOM_DOMAIN=preprod-validate.usetheo.dev
LOOP_RUNTIME_DOGFOOD_VERIFY_ZONE=usetheo.dev
LOOP_RUNTIME_DOGFOOD_VERIFY_RECORD=_loopscale-verify.preprod-validate
LOOP_RUNTIME_DOGFOOD_DNS_TOKEN_FILE="$SECRETS_DIR/validate-dns-token"
LOOP_RUNTIME_DOGFOOD_EDGE_FLEET_CONTEXT=core
CELL_CONTEXTS="cell-0 cell-1"
# A name under the database entry's wildcard (getloopscale/loop-runtime#732): on the cells it
# resolves to the internal load balancer, which the tenant egress policy opens on 5432.
LOOP_RUNTIME_DOGFOOD_DATABASE_ENTRY=validate.db.preprod.getloopscale.app:5432
# Every cluster, for the policy probes journey.
CLUSTER_CONTEXTS="core build cell-0 cell-1 secrets"
# Where the app lifecycle journey checks an app cannot reach the tenant pooler: Traefik
# publishes no database port here, and the pooler's pods have VPC addresses a cell could route
# to, so the journey dials one of them.
LOOP_RUNTIME_DOGFOOD_POOLER_TARGET=pooler-pod

# The caller's KUBECONFIG and AWS credentials are the ones to use.
kube_env() { :; }

# The client of run_sql: the clusters' nodes reach the database and this machine does not.
SQL_POD=validate-sql
sql_pod() {
  kubectl --context core apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $SQL_POD
  namespace: loop-runtime-system
  labels: { app.kubernetes.io/name: $SQL_POD }
spec:
  restartPolicy: Never
  activeDeadlineSeconds: 10800 # it ends by itself if nobody deletes it
  automountServiceAccountToken: false
  securityContext: { runAsNonRoot: true, runAsUser: 70, runAsGroup: 70, seccompProfile: { type: RuntimeDefault } }
  containers:
    - name: psql
      image: mirror.gcr.io/library/postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f
      command: ["sleep", "10800"]
      securityContext: { allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: { drop: ["ALL"] } }
      resources: { requests: { cpu: 10m, memory: 32Mi }, limits: { memory: 64Mi } }
      env:
        - { name: PGHOST, valueFrom: { secretKeyRef: { name: loop-runtime-db-credentials, key: host } } }
        - { name: PGPORT, valueFrom: { secretKeyRef: { name: loop-runtime-db-credentials, key: port } } }
        - { name: PGDATABASE, valueFrom: { secretKeyRef: { name: loop-runtime-db-credentials, key: database } } }
        - { name: PGUSER, value: loop_runtime_worker }
        - { name: PGPASSWORD, valueFrom: { secretKeyRef: { name: loop-runtime-db-credentials, key: worker-password } } }
        - { name: PGSSLMODE, value: require }
        - { name: PGCONNECT_TIMEOUT, value: "10" }
YAML
  kubectl --context core -n loop-runtime-system wait --for=condition=Ready "pod/$SQL_POD" --timeout=180s >/dev/null
}

# run_sql <psql arguments>: the SQL of standard input, on the platform's database.
run_sql() {
  kubectl --context core -n loop-runtime-system exec -i "$SQL_POD" -- psql --no-psqlrc -At -v ON_ERROR_STOP=1 "$@"
}

# stripe_webhook_enabled: the test account sends its events to preprod's console.
stripe_webhook_enabled() {
  curl -fsS --max-time 30 -H @<(printf 'Authorization: Bearer %s\n' "$(jq -er '."api-key"' "$SECRETS_DIR/stripe")") \
    "https://api.stripe.com/v1/webhook_endpoints?limit=100" |
    jq -e 'any(.data[]; .status == "enabled" and (.url | test("^https://[a-z]+\\.preprod\\.getloopscale\\.com/")))' >/dev/null
}

# app_reach: what is wrong with the repositories preprod's GitHub App reaches, or nothing when it
# reaches the fixture alone. Another repository is counted, never named: this goes to the log.
app_reach() (
  repo=$LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO api=(curl -sS --max-time 30 -H "Accept: application/vnd.github+json")
  unread="the repositories the GitHub App of preprod reaches: they could not be read"
  tmp=$(mktemp -d) && chmod 700 "$tmp" || { echo "$unread"; exit; }
  trap 'rm -rf "$tmp"' EXIT
  github_app_auth "$tmp" || { echo "$unread"; exit; }
  code=$("${api[@]}" -H @"$tmp/auth-header" -o "$tmp/installation" -w '%{http_code}' "$GITHUB_API/repos/$repo/installation") || code=000
  [[ "$code" != 404 ]] || { echo "the GitHub App of preprod, which is not installed on $repo"; exit; }
  id=$(jq -er '.id' "$tmp/installation") && owner=$(jq -er '.account.login' "$tmp/installation") || { echo "$unread (HTTP $code)"; exit; }
  # The token may read names and nothing else, and is revoked once they are read.
  code=$("${api[@]}" -H @"$tmp/auth-header" -o "$tmp/token" -w '%{http_code}' -d '{"permissions":{"metadata":"read"}}' "$GITHUB_API/app/installations/$id/access_tokens") || code=000
  jq -er '"Authorization: Bearer \(.token // empty)"' "$tmp/token" >"$tmp/token-header" || { echo "$unread (HTTP $code)"; exit; }
  code=$("${api[@]}" -H @"$tmp/token-header" -o "$tmp/repositories" -w '%{http_code}' "$GITHUB_API/installation/repositories?per_page=100") || code=000
  "${api[@]}" -H @"$tmp/token-header" -o /dev/null -X DELETE "$GITHUB_API/installation/token" || true
  count=$(jq -er '.total_count' "$tmp/repositories") || { echo "$unread (HTTP $code)"; exit; }
  settings="https://github.com/organizations/$owner/settings/installations/$id"
  if (( count > 1 )); then
    echo "its GitHub App limited to $repo: it reaches $count repositories. Leave only that one in $settings"
  elif ! jq -e --arg repo "$repo" 'any(.repositories[]; .full_name == $repo)' "$tmp/repositories" >/dev/null; then
    echo "its GitHub App on $repo, which it does not reach. Select that one alone in $settings"
  fi
)

# alert_rules: compares the alerts core's metrics store has loaded with the ones of this commit,
# by name and severity. Prints how many it loads, or fails with each difference (#600).
alert_rules() (
  tmp=$(mktemp -d) || exit 1
  trap 'rm -rf "$tmp"' EXIT
  python3 -I "$(dirname "${BASH_SOURCE[0]}")/../../staging/metrics-store/render_rules.py" "$tmp/rules" >"$tmp/render.log" 2>&1 ||
    { echo "the alerts of this commit, which could not be rendered: $(tail -n 1 "$tmp/render.log")"; exit 1; }
  kubectl --context core --request-timeout=60s -n monitoring exec deploy/metrics-store -c prometheus-server -- \
    wget -q -T 30 -O- 'http://127.0.0.1:9090/api/v1/rules?type=alert' >"$tmp/loaded.json" || true
  python3 -I - "$tmp" <<'PY'
import collections, glob, json, sys

import yaml

tmp = sys.argv[1]
want, loaded, broken = collections.Counter(), collections.Counter(), []
for path in glob.glob(tmp + "/rules/*.yml"):
    with open(path, encoding="utf-8") as f:
        for group in yaml.safe_load(f)["groups"]:
            want.update((r["alert"], r.get("labels", {}).get("severity", "")) for r in group["rules"] if "alert" in r)
try:
    with open(tmp + "/loaded.json", encoding="utf-8") as f:
        groups = json.load(f)["data"]["groups"]
except (ValueError, KeyError, TypeError):
    print("the alerts of core's metrics store, which could not be read")
    raise SystemExit(1)
for group in groups:
    for rule in group["rules"]:
        if rule["type"] == "alerting":
            loaded[rule["name"], rule["labels"].get("severity", "")] += 1
            if rule["health"] == "err":
                broken.append((rule["name"], ""))

def names(alerts):
    return ", ".join(sorted({name for name, _ in alerts}))

wrong = [f"{what}: {names(alerts)}" for what, alerts in (
    ("not loaded", want - loaded), ("not in the commit", loaded - want), ("cannot be evaluated", broken)) if alerts]
if wrong:
    print(f"the {want.total()} alert rules of this commit in core's metrics store, which has {loaded.total()}; " + "; ".join(wrong))
    raise SystemExit(1)
print(f"core's metrics store loads the {want.total()} alert rules of this commit")
PY
)

# need_commands, read_secrets and nothing_missing add to, and report, the caller's `missing`.
need_commands() {
  local tool
  for tool in "$@"; do
    command -v "$tool" >/dev/null || missing+=("the command $tool")
  done
  [[ -n "${KUBECONFIG:-}" ]] || missing+=("KUBECONFIG")
}

read_secrets() {
  local name
  mkdir -p "$SECRETS_DIR" && chmod 700 "$SECRETS_DIR" || return 1
  for name in "${SECRETS[@]}"; do
    [[ ! -s "$SECRETS_DIR/$name" ]] || continue
    (umask 077; aws secretsmanager get-secret-value --secret-id "loop-runtime/preprod/$name" \
      --query SecretString --output text >"$SECRETS_DIR/$name") || missing+=("the secret loop-runtime/preprod/$name")
  done
}

nothing_missing() {
  (( ${#missing[@]} > 0 )) || return 0
  printf 'preprod cannot be validated without %s\n' "${missing[@]}" >&2
  return 1
}

# prepare_billing: j13 signs up its own account, so it needs Stripe and the core cluster alone.
prepare_billing() {
  local missing=()
  need_commands aws curl go jq kubectl python3
  nothing_missing && read_secrets && nothing_missing || return 1
  kubectl --context core --request-timeout=30s get namespaces >/dev/null || missing+=("the API of core")
  stripe_webhook_enabled || missing+=("an enabled Stripe test webhook to preprod's console, which j13 needs")
  nothing_missing
}

# prepare: what a run needs, checked before any journey starts and named all at once.
prepare() {
  [[ "$BILLING" == off ]] || { prepare_billing; return; }
  local name cluster address reach rules missing=()
  need_commands aws curl docker git go helm jq kubectl openssl python3 ssh
  python3 -I -c 'import yaml' 2>/dev/null || missing+=("PyYAML, which renders the alert rules")
  if (( ${#missing[@]} == 0 )); then
    read_secrets || return 1
    if [[ -s "$SECRETS_DIR/github-app" ]]; then
      reach=$(app_reach)
      [[ -z "$reach" ]] || missing+=("$reach")
    fi
    for cluster in $CLUSTER_CONTEXTS; do
      kubectl --context "$cluster" --request-timeout=30s get namespaces >/dev/null || missing+=("the API of $cluster")
    done
    if rules=$(alert_rules); then echo "$rules"; else missing+=("$rules"); fi
    # It names the load balancer of loop-edge, and exists after the second apply of the stack.
    for name in cname.preprod.getloopscale.com "$LOOP_RUNTIME_DOGFOOD_CUSTOM_DOMAIN"; do
      python3 -I -c 'import socket, sys; socket.getaddrinfo(sys.argv[1], 443)' "$name" 2>/dev/null || missing+=("an address for $name")
    done
    # db-entry connects to the customer's database through the entry's internal load balancer.
    python3 -I -c 'import socket, sys; socket.getaddrinfo(sys.argv[1], 5432); socket.create_connection((sys.argv[1], 5432), 10).close()' \
      "${LOOP_RUNTIME_DOGFOOD_DATABASE_ENTRY%:*}" 2>/dev/null || missing+=("TCP 5432 to $LOOP_RUNTIME_DOGFOOD_DATABASE_ENTRY, the database entry")
    address=$(kubectl --context cell-0 -n default get service kubernetes -o jsonpath='{.spec.clusterIP}') && [[ -n "$address" ]] ||
      missing+=("the address of cell-0's API")
    LOOP_RUNTIME_DOGFOOD_SANDBOX_INTERNAL_ADDRS+=" $address:443"
  fi
  nothing_missing || return 1
  sql_pod || { echo "the pod $SQL_POD, which reaches the database, did not start" >&2; return 1; }
}

# finish: keeps the log and the screens' report as evidence, with every secret of the run and
# every session and token it made taken out, and removes those and the database client.
finish() {
  local code=0
  mkdir -p "$EVIDENCE_DIR" || code=1
  python3 -I - "$EVIDENCE_DIR" "$STATE_DIR" "$SECRETS_DIR" <<'PY' || code=1
import json, pathlib, sys

evidence, state, secrets = map(pathlib.Path, sys.argv[1:])

def strings(value):
    if isinstance(value, dict):
        value = list(value.values())
    if isinstance(value, list):
        return [s for v in value for s in strings(v)]
    return [str(value)]

found = set()
sources = [p for p in secrets.glob("*") if p.is_file()]
sources += [p for p in (state / "validate").rglob("*") if p.name in ("jwt", "session")]
for path in sources:
    text = path.read_text(errors="replace")
    try:
        values = strings(json.loads(text))
    except ValueError:
        values = [text]
    # A key of several lines is searched line by line too, as a log may wrap it.
    found.update(part.strip() for v in values for part in [v, *v.splitlines()])
found = sorted((s for s in found if len(s) >= 16 and not s.startswith("-----")), key=len, reverse=True)
for path in [*(state / "logs").glob("*.log"), state / "screens" / "report.json"]:
    if not path.is_file():
        continue
    text = path.read_text(errors="replace")
    for secret in found:
        text = text.replace(secret, "[redacted]")
    (evidence / path.name).write_text(text)
    for line in text.splitlines():
        if "[FAIL]" in line or line.lstrip().startswith("✘"):
            print(line)
PY
  rm -rf "$STATE_DIR" || code=1
  # A directory the caller gave is the caller's.
  [[ -n "${VALIDATE_SECRETS_DIR:-}" ]] || rm -rf "$SECRETS_DIR" || code=1
  if command -v kubectl >/dev/null && [[ -n "${KUBECONFIG:-}" ]]; then
    kubectl --context core -n loop-runtime-system delete pod "$SQL_POD" --ignore-not-found --wait=false >/dev/null || code=1
  fi
  return "$code"
}
