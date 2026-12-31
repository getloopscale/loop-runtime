#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# dev-loop.sh [--dry-run] [--keep] <sha> <journey> [<component>...]
#
# One round of the inner loop on the staging host. The dev images of <sha>, which
# .github/workflows/dev-image.yml published as ghcr.io/getloopscale/<image>:dev-<sha7>, replace the
# images of the named components in their Deployments (kubectl set image, no helm render), one
# journey of infra/validate/validate.sh runs against them, and every container goes back to the
# image it had before, the one the last deploy applied. Helm 3 diffs against its own last
# manifest, so the next deploy sees no drift once the images are back. --keep leaves the dev
# images in place; the next deploy and the 06:00 rebuild undo them.
# The round writes no status to GitHub: validate's status calls go to a stub on 127.0.0.1.
#
# The journey "impact" runs no journey filter: validate.sh picks the declared journey groups the
# paths changed since the commit staging runs reach (journey-impact.sh), runs them side by side as
# their own identities and binds the fixture's installation, as the official round does. That is
# how a batch is proven before its merge (batch-proof.sh). Its ceiling is the official round's
# budget (journey-plan.sh budget over every recorded group).
#
# With no component, the round swaps nothing: the journey runs from the commit under test against
# the images staging runs. That proves a fix to a journey or to a script validate.sh runs, which
# needs no image, without waiting for a merge, a deploy and the official round.
#
# DEV_LOOP_ENV="<component>:<KEY>=<value> ..." sets settings the deployed chart does not give
# the commit on the component's containers for the round, over the ConfigMap the chart loads;
# the round puts back each container's own entry, or none.
#
# Components:
#   api            release loop-runtime-api (loop-runtime-system, core)
#   cell-operator  release admission-policies (cosign-system, cell-1): the release operator, the
#                  barrier and the delivery agent in loop-runtime-system, which run one build
#                  (#1247, #1466)
#   tenant-operator release loop-runtime-tenant-operator (loop-runtime-system, core)
#
# Locks. deploy.sh, the official validate and the rebuild hold
# /run/loop-runtime-staging-platform.lock exclusively. A round holds it shared, so rounds on
# different components run side by side and none runs beside a deploy, a validate or a rebuild,
# and it holds /run/loop-runtime-staging-dev-<context>-<release>.lock exclusively, so two rounds
# never upgrade the same release. Each step has its own timeout, so a round holds the locks at most
# about the journey's ceiling plus 10 minutes, and a round that could reach 05:30 UTC, the
# rebuild's window, does not start.
#
# The journey's ceiling is about twice its measured time (journey_seconds below), so a round
# that overruns gives staging back soon. Any other journey of the official validate takes the
# time its journey groups are recorded to take on staging (DEV_LOOP_DURATIONS, by default
# infra/validate/environments/staging-journey-durations.json) plus the 20% journey-groups.sh
# allows before it warns. A journey in no group needs DEV_LOOP_JOURNEY_SECONDS.
#
# The API renders the snapshot the cell operator applies, so naming either swaps both: an API of
# the branch beside the cell operator of develop is refused by the cell for its operator level.
#
# --dry-run takes no lock and changes nothing: it reads the releases and prints every command
# that would change something.
set -euo pipefail

usage() { echo "usage: $0 [--dry-run] [--keep] <sha> <journey> [<component>...]" >&2; exit 2; }

dry=false keep=false
while [[ "${1:-}" == --* ]]; do
  case "$1" in
    --dry-run) dry=true ;;
    --keep) keep=true ;;
    *) usage ;;
  esac
  shift
done
[[ $# -ge 2 ]] || usage
sha="$1" journey="$2"
shift 2
components=("$@")
# The API and the cell operator go together, in this order.
paired=()
for c in "${components[@]}"; do
  case "$c" in api | cell-operator) ;; *) paired+=("$c") ;; esac
done
if [[ " ${components[*]} " =~ " api " || " ${components[*]} " =~ " cell-operator " ]]; then
  paired=(api cell-operator "${paired[@]}")
fi
components=("${paired[@]}")
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || { echo "dev-loop: '$sha' is not a full commit SHA" >&2; exit 2; }
tag="dev-${sha:0:7}"

lock_dir="${DEV_LOOP_LOCK_DIR:-/run}"
platform_lock="$lock_dir/loop-runtime-staging-platform.lock"
rebuild_window="${DEV_LOOP_REBUILD_WINDOW_UTC:-05:30}"
lock_wait="${DEV_LOOP_LOCK_WAIT_SECONDS:-3600}"
# Measured on staging on 2026-12-29: j10 29 to 36 s, cell-operator-deploy 355 s (steps 1 to 7).
declare -A journey_seconds=([j10]=90 [cell-operator-deploy]=720)
durations="${DEV_LOOP_DURATIONS:-$(dirname "${BASH_SOURCE[0]}")/../validate/environments/staging-journey-durations.json}"
# group_ceiling <label filter>: the recorded seconds of every group that holds a journey of the
# filter, summed once per group, plus 20% and rounded up; nothing when a journey is in no group.
group_ceiling() {
  [[ -r "$durations" ]] || return 0
  python3 -I -c '
import json, math, sys
groups = json.load(open(sys.argv[1]))["groups"]
total, seen = 0, set()
for journey in (j.strip() for j in sys.argv[2].split("||")):
    found = [g for g in groups if journey in (x.strip() for x in g.split(":", 1)[1].split("||"))]
    if not found:
        sys.exit(0)
    for g in found:
        if g not in seen:
            seen.add(g)
            total += groups[g]["seconds"]
print(math.ceil(total * 1.2))
' "$durations" "$1"
}
# impact_ceiling: the official round's budget, from every group the durations file records.
impact_ceiling() {
  local -a groups=()
  [[ -r "$durations" ]] || return 0
  mapfile -t groups < <(python3 -I -c 'import json, sys; print("\n".join(json.load(open(sys.argv[1]))["groups"]))' "$durations")
  bash "$(dirname "${BASH_SOURCE[0]}")/journey-plan.sh" budget "$durations" "${DEV_LOOP_PLACES:-2}" "${groups[@]}"
}
journey_max="${DEV_LOOP_JOURNEY_SECONDS:-${journey_seconds[$journey]:-}}"
if [[ -z "$journey_max" && "$journey" == impact ]]; then
  journey_max=$(impact_ceiling)
elif [[ -z "$journey_max" ]]; then
  journey_max=$(group_ceiling "$journey")
fi
[[ "$journey_max" =~ ^[0-9]+$ ]] || {
  echo "dev-loop: journey '$journey' has no measured ceiling; set DEV_LOOP_JOURNEY_SECONDS to about twice its time" >&2
  exit 2
}
checkout="${DEV_LOOP_DEPLOY_CHECKOUT:-/var/lib/loop-runtime-staging/deploy/checkout}"
deploy_state="${DEV_LOOP_DEPLOY_STATE:-/var/lib/loop-runtime-staging/deploy}"
repo_url="${DEV_LOOP_REPO:-https://github.com/getloopscale/loop-runtime.git}"
# GitHub, for the staging/validate of the commit staging runs, with the deployer's own token.
github_api="${DEV_LOOP_GITHUB_API:-https://api.github.com}"
github_repo="${DEV_LOOP_GITHUB_REPO:-getloopscale/loop-runtime}"
github_token_cmd="${DEV_LOOP_GITHUB_TOKEN_CMD:-/usr/local/lib/loop-runtime-staging/github-token.sh}"
registry="${DEV_LOOP_REGISTRY:-ghcr.io/getloopscale}"
stub_port="${DEV_LOOP_STUB_PORT:-18999}"
kenv="${DEV_LOOP_KENV:-/root/kenv.sh}"
# One file per component whose dev image may still run, written before the swap and removed
# only after the rollback succeeded: the official validate refuses to run while one is there.
# Its one line is "<image ref> <sha> <UTC time the swap started>".
left_dir="${DEV_LOOP_LEFT_DIR:-/var/lib/loop-runtime-staging/dev-images-left}"

# The helm release names only the round's lock: two rounds must not swap one release at once.
declare -A release=([api]=loop-runtime-api [cell-operator]=admission-policies [tenant-operator]=loop-runtime-tenant-operator)
# Where the component's Deployments run, which is not always its release's namespace: the cell
# operator's three run in loop-runtime-system from the admission-policies release in cosign-system.
declare -A workload_ns=([api]=loop-runtime-system [cell-operator]=loop-runtime-system [tenant-operator]=loop-runtime-system)
declare -A context=([api]=core [cell-operator]=cell-1 [tenant-operator]=core)
declare -A image=([api]=loopruntime-api [cell-operator]=loopruntime-cell-operator [tenant-operator]=loopruntime-tenant-operator)
declare -A lock_fd=([api]=7 [cell-operator]=8 [tenant-operator]=6)
for c in "${components[@]}"; do
  [[ -n "${release[$c]:-}" ]] || { echo "dev-loop: unknown component '$c' (${!release[*]})" >&2; exit 2; }
done

started=$(date +%s)
mark() { printf 'dev-loop: %4ds %s\n' "$(( $(date +%s) - started ))" "$*"; }
mark "components: ${components[*]:-none, the journey alone}; journey $journey, ceiling ${journey_max}s"
# Runs a command that changes the platform, or prints it under --dry-run. What it runs gets no
# lock descriptor, so a leftover child never keeps the locks after the round.
change() {
  if $dry; then
    printf 'dry-run:'; printf ' %q' "$@"; printf '\n'
  else
    "$@" 6>&- 7>&- 8>&- 9>&-
  fi
}

# Refuses a round that could still hold the locks when the rebuild's window opens at 05:30 UTC.
window_check() {
  local now start budget=$(( journey_max + 600 ))
  now=$(date -u +%s)
  start=$(date -u -d "$(date -u +%F) $rebuild_window" +%s)
  (( now >= start + 3600 )) && start=$(( start + 86400 ))
  if (( now >= start - budget && now < start + 3600 )); then
    echo "dev-loop: a round of up to ${budget}s started now could hold the lock in the rebuild's hour from $rebuild_window UTC" >&2
    exit 1
  fi
}

# The tag must exist before any swap: a missing one would roll out pull errors.
image_exists() {
  local repo="${registry#ghcr.io/}/$1" token
  token=$(curl -fsS "https://ghcr.io/token?scope=repository:${repo}:pull" | python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])')
  curl -fsS -o /dev/null -H "Authorization: Bearer ${token}" \
    -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
    "https://ghcr.io/v2/${repo}/manifests/${tag}"
}

# Whether a deploy, a validate or a rebuild waits for the platform lock: an exclusive request in
# /proc/locks ("-> FLOCK ADVISORY WRITE") on the lock file's inode.
exclusive_waiting() {
  local major minor inode id
  read -r major minor inode < <(stat -c '%Hd %Ld %i' "$platform_lock")
  # The kernel writes the file as <major>:<minor>:<inode>, major and minor in two hex digits.
  id=$(printf '%02x:%02x:%s' "$major" "$minor" "$inode")
  awk -v id="$id" '$2 == "->" && $3 == "FLOCK" && $5 == "WRITE" && $7 == id { found = 1 } END { exit !found }' /proc/locks
}

# Whether develop has work the round must let go first, read where deploy.sh decides it: a
# head that deploy.sh has not handled and whose artifacts run did not fail, or a deployed commit
# in validate-next that waits for its validation. deploy.sh takes the lock with --nonblock, so
# it never waits in the kernel, and exclusive_waiting cannot see it.
# validate_state <sha>: the state of the commit's newest staging/validate, or "none".
validate_state() {
  local token
  token=$(GITHUB_APP_FALLBACK_TOKEN_FILE=/etc/loop-runtime-staging/github-status-token bash "$github_token_cmd") \
    || { echo "dev-loop: no GitHub token from $github_token_cmd" >&2; exit 1; }
  curl -fsS --max-time 30 -H @<(printf 'Authorization: Bearer %s\n' "$token") -H "Accept: application/vnd.github+json" \
    "$github_api/repos/$github_repo/commits/$1/status?per_page=100" | python3 -c '
import json, sys
answer = json.load(sys.stdin)
states = [s["state"] for s in answer["statuses"] if s["context"] == "staging/validate"]
if not states and answer["total_count"] > len(answer["statuses"]):
    sys.exit("more than one page of statuses: staging/validate was not read")
print(states[0] if states else "none")
' || { echo "dev-loop: could not read the staging/validate of ${1:0:7}" >&2; exit 1; }
}

develop_due() {
  local head state
  if [[ -s "$deploy_state/validate-next" ]]; then
    due="the validation of develop's $(cut -c1-7 "$deploy_state/validate-next")"
    return 0
  fi
  head=$(git ls-remote "$repo_url" refs/heads/develop | cut -f1)
  [[ "$head" =~ ^[0-9a-f]{40}$ ]] || { echo "dev-loop: no develop head on $repo_url (got '$head')" >&2; exit 1; }
  if [[ ! -f "$deploy_state/handled" || "$(<"$deploy_state/handled")" != "$head" ]] &&
    [[ ! -f "$deploy_state/failed-build" || "$(<"$deploy_state/failed-build")" != "$head "* ]]; then
    due="the deploy of develop's ${head:0:7}"
    return 0
  fi
  # The commit staging runs holds the round until its validation has a final result: one that
  # runs, was stopped or never started may be run again, and a round would change what it tests.
  [[ -f "$deploy_state/handled" ]] || { due="a first deploy of develop"; return 0; }
  head=$(<"$deploy_state/handled")
  state=$(validate_state "$head")
  case "$state" in
    success|failure|error) return 1 ;;
  esac
  due="a final staging/validate of develop's ${head:0:7} (now: $state)"
  return 0
}

# flock(2) wakes its waiters in no order, so a shared holder that queues beside an exclusive
# waiter can starve it: a round takes the shared lock only when nobody waits for it exclusively
# and develop has nothing due, and polls until then.
take_platform_lock_shared() {
  local deadline=$(( $(date +%s) + lock_wait )) due="" said="" next_develop_check=0
  while :; do
    # git ls-remote each 20 s at most, not on every 2 s poll.
    if (( $(date +%s) >= next_develop_check )); then
      develop_due || due=""
      next_develop_check=$(( $(date +%s) + 20 ))
      if [[ -n "$due" && "$due" != "$said" ]]; then
        mark "waiting for $due"
        said="$due"
      fi
    fi
    if [[ -z "$due" ]] && ! exclusive_waiting && flock -s --nonblock 9; then
      # Develop's head may have moved while the round waited for the lock.
      if develop_due; then
        flock -u 9
        next_develop_check=0
        continue
      fi
      return 0
    fi
    (( $(date +%s) < deadline )) || { echo "dev-loop: $platform_lock not free within ${lock_wait}s" >&2; exit 75; }
    sleep 2
  done
}

# The dev images every cluster runs, for the round's report: rounds on different components see
# each other's images.
live_dev_images() {
  local ctx
  for ctx in core cell-0 cell-1; do
    # A pod being deleted is left out: after a rollback its old pods still terminate.
    kubectl --context "$ctx" get pods -A -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}|{.metadata.namespace}/{.metadata.name} {.spec.containers[*].image}{"\n"}{end}' |
      awk -F'|' -v ctx="$ctx" '$1 == "" && $2 ~ /:dev-[0-9a-f]+/ { print "dev-loop:   " ctx " " $2 }'
  done
}

# shellcheck disable=SC1090
[[ -r "$kenv" ]] && . "$kenv" >/dev/null 2>&1
window_check
for c in "${components[@]}"; do
  image_exists "${image[$c]}" || { echo "dev-loop: ${registry}/${image[$c]}:${tag} is not published (dev-image.yml)" >&2; exit 1; }
done
mark "images ${tag} published"

# The commit under test, from the deploy checkout, which holds the commit staging runs. A commit
# without it would put a platform older than staging's under the journey, which then fails on
# fixes the commit lacks: the round refuses it before any lock.
work="$(mktemp -d /var/tmp/dev-loop.XXXXXX)"
git clone --quiet --no-checkout --shared "$checkout" "$work/src"
git -C "$work/src" fetch --quiet "$repo_url" "$sha"
git -C "$work/src" -c advice.detachedHead=false checkout --quiet "$sha"
staging_runs=$(<"$deploy_state/handled")
if ! git -C "$work/src" merge-base --is-ancestor "$staging_runs" "$sha"; then
  echo "dev-loop: ${sha:0:7} does not hold ${staging_runs:0:7}, the develop commit staging runs: rebase it on develop first" >&2
  rm -rf "$work"
  exit 2
fi

if $dry; then
  echo "dry-run: flock -s --wait $lock_wait $platform_lock, then flock --wait $lock_wait $lock_dir/loop-runtime-staging-dev-<context>-<release>.lock for ${components[*]}"
else
  exec 9>"$platform_lock"
  take_platform_lock_shared

  window_check
  for c in "${components[@]}"; do
    # Named after the helm release, which is what two rounds must not upgrade at once.
    eval "exec ${lock_fd[$c]}>\"\$lock_dir/loop-runtime-staging-dev-\${context[\$c]}-\${release[\$c]}.lock\""
    flock --wait "$lock_wait" "${lock_fd[$c]}" || { echo "dev-loop: a round on $c still runs after ${lock_wait}s" >&2; exit 75; }
  done
  mark "locks held"
fi
mark "dev images live at the start:"
live_dev_images

swapped=()
stub=""

restore() {
  local status=$?
  [[ -n "$stub" ]] && kill "$stub" 2>/dev/null
  if ! $keep; then
    for c in "${swapped[@]}"; do
      if set_images "$c" "$work/before-$c" && set_env "$c" "$work/env-before-$c" && wait_rollouts "$c" "$work/before-$c"; then
        change rm -f "$left_dir/$c"
        mark "$c back on its images before the round"
      else
        status=1
        mark "$c NOT rolled back: $left_dir/$c stays, and the official validate refuses to run"
      fi
    done
  fi
  mark "dev images live at the end:"
  live_dev_images || true
  mark "round done, exit $status; work in $work"
  exit "$status"
}
trap restore EXIT
trap 'exit 130' INT TERM

# Every container of the component's Deployments that runs its image, as "<deployment>
# <container> <image>" lines: what the round swaps, and what restore puts back.
containers_of() {
  local c="$1"
  kubectl --context "${context[$c]}" -n "${workload_ns[$c]}" get deploy -o json | tee "$work/deploy-$c.json" | python3 -c '
import json, sys
repo = sys.argv[1] + ":"
for d in json.load(sys.stdin)["items"]:
    for k in d["spec"]["template"]["spec"].get("containers", []):
        if k["image"].startswith(repo):
            print(d["metadata"]["name"], k["name"], k["image"])
' "${registry}/${image[$c]}"
}
# set_images <component> <file of "<deployment> <container> <image>" lines>
set_images() {
  local c="$1" d k img
  while read -r d k img; do
    change kubectl --context "${context[$c]}" -n "${workload_ns[$c]}" set image "deploy/$d" "$k=$img" || return 1
  done <"$2"
}
# The settings DEV_LOOP_ENV gives a component ("<component>:<KEY>=<value> ..."), one per line.
env_of() {
  local entry
  for entry in ${DEV_LOOP_ENV:-}; do
    [[ "$entry" == "$1:"*=* ]] && printf '%s\n' "${entry#*:}"
  done
}
# set_env <component> <file>: the file holds "<deployment> <container> <setting>..." lines, a
# setting being KEY=value or KEY- (no entry), as kubectl set env takes them.
set_env() {
  local c="$1" d k settings
  while read -r d k settings; do
    # shellcheck disable=SC2086
    change kubectl --context "${context[$c]}" -n "${workload_ns[$c]}" set env "deploy/$d" -c "$k" $settings || return 1
  done <"$2"
}
# What each swapped container has for every key the round sets: its own env entry, which wins
# over the chart's ConfigMap, or none.
env_before() {
  local c="$1"
  shift
  python3 -c '
import json, sys
deploys = {d["metadata"]["name"]: d for d in json.load(open(sys.argv[1]))["items"]}
keys = [kv.split("=", 1)[0] for kv in sys.argv[3:]]
for line in open(sys.argv[2]):
    name, container, _ = line.split()
    spec = next(k for k in deploys[name]["spec"]["template"]["spec"]["containers"] if k["name"] == container)
    have = {e["name"]: e.get("value") for e in spec.get("env", []) if "valueFrom" not in e}
    print(name, container, " ".join(f"{k}={have[k]}" if have.get(k) is not None else f"{k}-" for k in keys))
' "$work/deploy-$c.json" "$work/before-$c" "$@"
}

wait_rollouts() {
  local c="$1" d
  for d in $(cut -d' ' -f1 "$2" | sort -u); do
    change kubectl --context "${context[$c]}" -n "${workload_ns[$c]}" rollout status "deploy/$d" --timeout=240s || return 1
  done
}

for c in "${components[@]}"; do
  containers_of "$c" >"$work/before-$c"
  [[ -s "$work/before-$c" ]] || { echo "dev-loop: no Deployment in ${context[$c]}/${workload_ns[$c]} runs ${image[$c]}" >&2; exit 1; }
  awk -v img="${registry}/${image[$c]}:${tag}" '{ print $1, $2, img }' "$work/before-$c" >"$work/dev-$c"
  mapfile -t settings < <(env_of "$c")
  : >"$work/env-dev-$c"
  : >"$work/env-before-$c"
  if (( ${#settings[@]} > 0 )); then
    env_before "$c" "${settings[@]}" >"$work/env-before-$c"
    awk -v s="${settings[*]}" '{ print $1, $2, s }' "$work/before-$c" >"$work/env-dev-$c"
  fi
  swapped+=("$c")
  change mkdir -p "$left_dir"
  if ! $dry; then
    echo "${registry}/${image[$c]}:${tag} ${sha} $(date -u +%FT%TZ)" >"$left_dir/$c"
  fi
  set_env "$c" "$work/env-dev-$c" || exit 1
  set_images "$c" "$work/dev-$c" || exit 1
  mark "$c: $(wc -l <"$work/dev-$c") containers set to $tag"
done
for c in "${components[@]}"; do
  wait_rollouts "$c" "$work/dev-$c" || exit 1
done
mark "rolled out"

# The journey, from the commit under test, with validate's GitHub calls answered by the stub. A
# write (a status, an alarm issue, its comment, its closing) stays in the stub's log, so the round
# writes nothing to GitHub. A read goes to GitHub with the caller's own headers and comes back as
# GitHub answered it: validate's prepare reads the open alarm issues before it clears the
# openai-key alarm (alarm.sh check-openai-key, #2029), and an impact round reads the fixture's
# installation.
mkdir -p "$work/state/logs"
if ! $dry; then
  python3 -c '
import http.server, sys, urllib.error, urllib.request
upstream = sys.argv[3].rstrip("/")
log = open(sys.argv[2], "a", buffering=1)
class Stub(http.server.BaseHTTPRequestHandler):
    def write(self):
        size = int(self.headers.get("Content-Length") or 0)
        log.write(self.command + " " + self.path + " " + self.rfile.read(size).decode(errors="replace") + "\n")
        self.send_response(201 if self.command == "POST" else 200)
        self.send_header("Content-Type", "application/json"); self.end_headers()
        self.wfile.write(b"{}")
    do_POST = do_PATCH = do_PUT = do_DELETE = write
    def do_GET(self):
        headers = {k: v for k, v in self.headers.items() if k.lower() in ("authorization", "accept", "x-github-api-version")}
        try:
            with urllib.request.urlopen(urllib.request.Request(upstream + self.path, headers=headers), timeout=30) as answer:
                status, kind, body = answer.status, answer.headers.get("Content-Type", "application/json"), answer.read()
        except urllib.error.HTTPError as refused:
            status, kind, body = refused.code, refused.headers.get("Content-Type", "application/json"), refused.read()
        except (urllib.error.URLError, OSError) as failed:
            status, kind, body = 502, "application/json", ("{\"message\": \"the dev round could not reach %s: %s\"}" % (upstream, failed)).encode()
        log.write("GET " + self.path + " -> " + str(status) + "\n")
        self.send_response(status); self.send_header("Content-Type", kind); self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args): pass
http.server.HTTPServer(("127.0.0.1", int(sys.argv[1])), Stub).serve_forever()
' "$stub_port" "$work/state/status-calls.log" "$github_api" 6>&- 7>&- 8>&- 9>&- &
  stub=$!
  # validate posts its pending status first: the stub must answer before the journey starts.
  for _ in $(seq 50); do
    curl -fsS -o /dev/null -X POST "http://127.0.0.1:${stub_port}/ready" 2>/dev/null && break
    kill -0 "$stub" 2>/dev/null || { echo "dev-loop: the status stub on port ${stub_port} exited" >&2; exit 1; }
    sleep 0.2
  done
  curl -fsS -o /dev/null -X POST "http://127.0.0.1:${stub_port}/ready" || { echo "dev-loop: the status stub on port ${stub_port} never answered" >&2; exit 1; }
fi
journey_status=0
# The journey runs on the dev image on purpose, so validate's refusal of a platform with a dev
# image left on it reads an empty directory of the round; the official validate reads the real one.
mkdir -p "$work/no-dev-images-left"
# A named journey runs as one group with no fixture binding and no screen; the impact round
# starts from the commit staging runs as its last green and full round, so validate.sh picks the
# groups by the paths changed since it.
# DEV_LOOP_BIND_FIXTURE=yes binds the fixture's installation to the round's identity, as the
# official round does, for the journeys that push to the fixture (failed-spec-rerun.sh).
round_env=(VALIDATE_JOURNEYS="$journey" VALIDATE_BIND_CMD=true VALIDATE_SCREENS_CMD=true)
[[ "${DEV_LOOP_BIND_FIXTURE:-}" != yes ]] || round_env=(VALIDATE_JOURNEYS="$journey" VALIDATE_SCREENS_CMD=true)
if [[ "$journey" == impact ]]; then
  round_env=()
  mkdir -p "$work/state/validate/impact"
  echo "$staging_runs" >"$work/state/validate/impact/last-green"
  echo "$staging_runs $(date +%s)" >"$work/state/validate/impact/last-full"
fi
(cd "$work/src" && change timeout --kill-after=30 "$journey_max" env DEPLOY_STATE_DIR="$work/state" \
  VALIDATE_DEV_IMAGES_LEFT_DIR="$work/no-dev-images-left" \
  DEPLOY_GITHUB_API="http://127.0.0.1:${stub_port}" GITHUB_APP_API=https://api.github.com \
  "${round_env[@]}" bash infra/validate/validate.sh staging "$sha") || journey_status=$?
mark "journey $journey exit $journey_status; log $work/state/logs/${sha}.validate.log"
exit "$journey_status"
