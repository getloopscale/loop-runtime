#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Deploys the head of develop to staging, pulled from the staging host by
# loop-runtime-staging-deploy.timer. Nothing on GitHub reaches the host: no runner, no
# credential of the host in the repository. The host reports back through commit
# statuses, with a token that lives only on the host.
#
# One run:
#   1. Reads the head of develop. Nothing to do when that commit was already handled.
#   2. Waits for the `artifacts` workflow of the commit, which publishes
#      :develop-<sha7> for every engine image the commit changed. A failed build is
#      reported as staging/deploy failure, once, and the commit is not deployed until
#      the run is re-run: the failed attempt is remembered, not the commit.
#   3. Pins each engine image to the newest develop build: the newest commit of develop,
#      from the head back to the one the running image came from, whose image is
#      published; with none, the tag the previous deploy ran. A commit whose deploy
#      failed, or that the timer skipped because develop moved on, still published its
#      images, and they reach staging with the next deploy. The first deploy starts
#      from the tags platformImages.tags pins in the staging environment. The images
#      other repositories build (loopconsole and loopconsole-dashboard from
#      getloopscale/loop-console, looptrace from getloopscale/looptrace) keep the pins in git.
#   4. Runs `task staging:platform` at that commit with those pins, syncing only the releases
#      whose inputs changed (infra/staging/sync-changed.sh), applies the commit's
#      edge Caddyfile when it differs from the installed one, and reports staging/deploy
#      success or failure on the commit.
#   5. After a successful deploy, hands the commit to its validation: writes it to
#      $STATE_DIR/validate-next and starts loop-runtime-staging-validate.service, which runs
#      infra/staging/validate.sh of the checkout under the same lock, with a time limit of its
#      own (validate-deployed.sh, #1123). The validation reports staging/validate; the commit
#      stays handled, so it is not deployed again. A handled head whose deploy succeeded and
#      that has no staging/validate at all is handed to its validation again
#      (validation_missing).
#
# Everything outside the host is reached through variables, so a test can stand in for
# GitHub, the registry and the platform task.
set -euo pipefail

REPO="${DEPLOY_REPO:-getloopscale/loop-runtime}"
REMOTE="${DEPLOY_REMOTE:-https://github.com/${REPO}.git}"
BRANCH="${DEPLOY_BRANCH:-develop}"
GITHUB_API="${DEPLOY_GITHUB_API:-https://api.github.com}"
REGISTRY="${DEPLOY_REGISTRY:-https://ghcr.io}"
IMAGE_NAMESPACE="${DEPLOY_IMAGE_NAMESPACE:-getloopscale}"
# Where the registry issues pull tokens, and the service it issues them for. GHCR gives
# an anonymous token for a public image; a registry that gives none reads "user:password"
# from DEPLOY_REGISTRY_AUTH_FILE.
REGISTRY_TOKEN_URL="${DEPLOY_REGISTRY_TOKEN_URL:-$REGISTRY/token}"
REGISTRY_SERVICE="${DEPLOY_REGISTRY_SERVICE:-ghcr.io}"
REGISTRY_AUTH_FILE="${DEPLOY_REGISTRY_AUTH_FILE:-}"
STATE_DIR="${DEPLOY_STATE_DIR:-/var/lib/loop-runtime-staging/deploy}"
TOKEN_FILE="${DEPLOY_STATUS_TOKEN_FILE:-/etc/loop-runtime-staging/github-status-token}"
PLATFORM_CMD="${DEPLOY_PLATFORM_CMD:-task staging:platform}"
# How long a commit with no artifacts run yet is waited for before it is deployed with
# the images it already has (a commit whose paths no build watches).
RUN_GRACE_SECONDS="${DEPLOY_RUN_GRACE_SECONDS:-900}"
# The images other repositories publish (getloopscale/loop-console, loop-trace, loop-mem,
# loop-rag, loop-guardrails, loop-prompt, loop-store, loop-skills, loop-databases and
# loop-sandbox). No commit here builds them, so their pins are always the ones in git. A
# test fails when staging pins an image that is neither here nor in release-artifacts.yml.
EXTERNAL_IMAGES="loopconsole loopconsole-dashboard looptrace loopmem looprag loopguardrails loopprompt loopstore loopskills loopdatabases loopsandbox"
STATUS_URL_BASE="${DEPLOY_STATUS_URL_BASE:-https://staging.getloopscale.com}"
# What starts the validation of a deployed commit, given its SHA. Empty: start_validation, which
# hands the commit to loop-runtime-staging-validate.service.
VALIDATE_CMD="${DEPLOY_VALIDATE_CMD:-}"
SYSTEMCTL="${DEPLOY_SYSTEMCTL:-systemctl}"
VALIDATE_UNIT=loop-runtime-staging-validate.service
# How many develop commits, from the head back, are searched for an image's newest build.
PIN_SEARCH_DEPTH="${DEPLOY_PIN_SEARCH_DEPTH:-50}"
# How many of those registry reads run at once.
PIN_SEARCH_JOBS="${DEPLOY_PIN_SEARCH_JOBS:-8}"
# The edge Caddyfile `task staging:edge` installed, and the command that applies a new
# one, given its path. Empty: the checkout's infra/staging/edge/apply-caddyfile.sh.
EDGE_CADDYFILE="${DEPLOY_EDGE_CADDYFILE:-/etc/loop-runtime-edge/Caddyfile}"
EDGE_APPLY_CMD="${DEPLOY_EDGE_APPLY_CMD:-}"
# Where `task staging:db-entry` installed the public database entry (db-entry.sh and
# db-entry.nft), and the command that applies the commit's, run from the checkout. Empty: that
# task.
# The CA the edge trusts for the AWS emulator, the emulator's current CA, and the command that
# sets the edge up again, run from the checkout. Empty: `task staging:edge`.
EDGE_ORIGIN_CA="${DEPLOY_EDGE_ORIGIN_CA:-/etc/loop-runtime-edge/emulator-ca.pem}"
EMULATOR_CA="${DEPLOY_EMULATOR_CA:-/var/lib/aws-emulator/.aws/emulator/9597/ca.pem}"
EDGE_SETUP_CMD="${DEPLOY_EDGE_SETUP_CMD:-task staging:edge}"
# The edge resolver's unit, which only `task staging:edge` sets up (with resolver.env), and the
# command that runs the commit's resolver, given the checkout. Empty: the checkout's
# infra/staging/edge/resolver.sh.
EDGE_RESOLVER_UNIT="${DEPLOY_EDGE_RESOLVER_UNIT:-/etc/systemd/system/loop-runtime-edge-resolver.service}"
EDGE_RESOLVER_CMD="${DEPLOY_EDGE_RESOLVER_CMD:-}"
DB_ENTRY_DIR="${DEPLOY_DB_ENTRY_DIR:-/usr/local/lib/loop-runtime-staging}"
DB_ENTRY_APPLY_CMD="${DEPLOY_DB_ENTRY_APPLY_CMD:-task staging:db-entry}"
# The command that loads the commit's alert rules into the metrics store, run from the checkout.
# Empty: the checkout's infra/staging/metrics-store/push-rules.sh.
METRICS_STORE_CMD="${DEPLOY_METRICS_STORE_CMD:-}"
# Where `task staging:nightly` installs the scripts the nightly rebuild and the alarms run. A
# deploy replaces them with the commit's copies; a directory that does not exist is skipped.
HOST_SCRIPTS_DIR="${DEPLOY_HOST_SCRIPTS_DIR:-/usr/local/lib/loop-runtime-staging}"
# The EKS clusters staging runs on, and the command that lists the ones the emulator has, one
# name a line. Empty: the emulator's EKS list-clusters. The emulator keeps its clusters in
# memory: after a host reboot it comes back with none (#1960).
STAGING_CLUSTERS="${DEPLOY_STAGING_CLUSTERS:-loop-runtime-staging-core loop-runtime-staging-build loop-runtime-staging-cell-0 loop-runtime-staging-cell-1 loop-runtime-staging-secrets}"
CLUSTERS_CMD="${DEPLOY_CLUSTERS_CMD:-}"
EMULATOR_HOME="${DEPLOY_EMULATOR_HOME:-/var/lib/aws-emulator}"
EMULATOR_PORT="${DEPLOY_EMULATOR_PORT:-9597}"
# The rebuild unit a deploy starts when the clusters are gone, and the emulator's unit. The
# emulator loses its clusters on any restart, a reboot or a crash within one boot alike.
REBUILD_UNIT=loop-runtime-staging-rebuild.service
EMULATOR_UNIT="${DEPLOY_EMULATOR_UNIT:-aws-emulator.service}"

CHECKOUT="$STATE_DIR/checkout"
LOGS="$STATE_DIR/logs"
mkdir -p "$STATE_DIR" "$LOGS"

log() { printf '%s staging-deploy: %s\n' "$(date -u +%FT%TZ)" "$*" >&2; }
fail() { log "error: $*"; exit 1; }

# The token GitHub calls carry: an installation token of the staging GitHub App, minted or
# reused by github-token.sh beside this script; without the App, the token in TOKEN_FILE.
# It is read right before each call and reaches curl through a file descriptor, never
# the process list.
# The copy the timer runs may have been installed without the script beside it; it reads
# TOKEN_FILE until it hands over to the commit's own deploy.sh.
GITHUB_TOKEN_CMD="$(dirname "${BASH_SOURCE[0]}")/github-token.sh"
github_token() {
  if [[ ! -f "$GITHUB_TOKEN_CMD" ]]; then
    tr -d '[:space:]' <"$TOKEN_FILE"
    return
  fi
  GITHUB_APP_API="${GITHUB_APP_API:-$GITHUB_API}" GITHUB_APP_FALLBACK_TOKEN_FILE="$TOKEN_FILE" bash "$GITHUB_TOKEN_CMD"
}
github_token >/dev/null || fail "no GitHub token: give the host the staging GitHub App (github-deploy-app.json) or write a fine-grained token with Commit statuses read and write on $REPO to $TOKEN_FILE"

github() {
  local token
  token=$(github_token) || return 1
  curl -fsS --max-time 30 -H @<(printf 'Authorization: Bearer %s\n' "$token") -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" "$@"
}

# status <sha> <state> <description>: the staging/deploy commit status.
status() {
  local body
  body=$(jq -n --arg state "$2" --arg description "$3" --arg context "staging/deploy" \
    --arg target "$STATUS_URL_BASE" '{state: $state, description: $description, context: $context, target_url: $target}')
  github -X POST -H "Content-Type: application/json" "$GITHUB_API/repos/$REPO/statuses/$1" -d "$body" >/dev/null \
    || fail "could not post staging/deploy $2 on $1"
}

# start_validation <sha>: hands the deployed commit to the validation unit and starts it without
# waiting. The unit waits for the lock this run holds, which it releases when it exits.
# Each step returns its own failure: the caller's || turns off set -e inside the function.
start_validation() {
  echo "$1" >"$STATE_DIR/validate-next.new" || return 1
  mv -f "$STATE_DIR/validate-next.new" "$STATE_DIR/validate-next" || return 1
  $SYSTEMCTL start --no-block "$VALIDATE_UNIT" || return 1
  log "${1:0:7}: handed to $VALIDATE_UNIT"
}

# hand_to_validation <sha>: starts the validation of a deployed commit (VALIDATE_CMD, by default
# start_validation). A commit whose checkout has no validate.sh is not validated.
hand_to_validation() {
  local cmd=$VALIDATE_CMD
  if [[ -z "$cmd" ]]; then
    if [[ ! -f "$CHECKOUT/infra/staging/validate.sh" ]]; then
      log "${1:0:7} has no infra/staging/validate.sh; not validated"
      return 0
    fi
    cmd=start_validation
  fi
  $cmd "$1" || fail "${1:0:7}: its validation could not be started (exit $?)"
}

# validation_missing <sha>: whether the commit's last staging/deploy is success and it has no
# staging/validate at all, by the combined status, which holds the newest status of each context
# however many statuses the commit has. That is a deploy whose validation never started: the rebuild took the
# lock before the validation unit, or the unit could not start. A validation that started posts
# pending first, and failure on any exit, so a commit with any staging/validate is left alone.
# The combined status is paged, 100 contexts at most a page, so every page is read until
# total_count contexts were. Every jq step fails the run on an answer it cannot read: the
# function runs inside an if, where set -e does not stop it, and a run that read nothing cannot
# say the validation is not missing.
validation_missing() {
  local page=1 answer statuses='[]' total missing
  while :; do
    answer=$(github "$GITHUB_API/repos/$REPO/commits/$1/status?per_page=100&page=$page") \
      || fail "could not read the statuses of ${1:0:7}"
    total=$(jq -e '.total_count | numbers' <<<"$answer") \
      || fail "the statuses of ${1:0:7} are not a combined status: ${answer:0:200}"
    statuses=$(jq -c --argjson more "$(jq -c '.statuses' <<<"$answer")" '. + $more' <<<"$statuses") \
      || fail "the statuses of ${1:0:7} could not be read"
    (( $(jq 'length' <<<"$statuses") < total )) || break
    [[ "$(jq '.statuses | length' <<<"$answer")" -gt 0 ]] || fail "the statuses of ${1:0:7} end before their total_count of $total"
    page=$(( page + 1 ))
  done
  missing=$(jq -r '((first(.[] | select(.context == "staging/deploy")) | .state) == "success"
    and (any(.[]; .context == "staging/validate") | not))' <<<"$statuses") \
    || fail "the statuses of ${1:0:7} could not be read"
  [[ "$missing" == true ]]
}

# emulator_clusters: the names of the EKS clusters the emulator has, one a line.
emulator_clusters() {
  if [[ -n "$CLUSTERS_CMD" ]]; then
    bash -c "$CLUSTERS_CMD"
    return
  fi
  local dir="$EMULATOR_HOME/.aws/emulator/$EMULATOR_PORT"
  AWS_CONFIG_FILE="$dir/config" AWS_SHARED_CREDENTIALS_FILE="$dir/emulator_credentials" AWS_CA_BUNDLE="$dir/ca.pem" \
    AWS_ENDPOINT_URL="https://localhost:$EMULATOR_PORT" AWS_REGION=us-east-1 \
    aws eks list-clusters --query 'clusters[]' --output text | tr '\t' '\n'
}

# monotonic <property> <unit>: a unit's monotonic timestamp, in microseconds since this boot;
# 0 when it has none this boot.
monotonic() {
  local value
  value=$($SYSTEMCTL show --property="$1" --value "$2") && [[ "$value" =~ ^[0-9]+$ ]] \
    || fail "could not read $1 of $2 (got '${value:-}')"
  echo "$value"
}

# ensure_clusters <sha>: stops the run when a staging cluster is gone, as after a host reboot or
# any other restart of the emulator, which comes back with none. Every deploy failed on it until
# someone rebuilt staging, and a head already handled was not even tried (#1960).
#
# When the emulator started after the last rebuild ended, something other than a rebuild
# restarted it: the run reports it on the head and starts the rebuild, which takes the lock once
# this run releases it and hands the head back to the deploy timer when it is done. A reboot
# counts, since systemd forgets the rebuild's last exit with the boot. When the emulator started
# before the last rebuild ended, that rebuild left it without the clusters: the run fails, and
# starts no other rebuild, which would run again every time this one failed.
#
# The comparison holds only while no rebuild runs: a running rebuild has restarted the emulator,
# which is then newer than the last rebuild's exit, and the run would start a second one. The
# deploy unit and the rebuild unit take the same lock, so a deploy never runs during a rebuild; a
# run that finds one running anyway was started without the lock, and fails before it compares.
ensure_clusters() {
  local listed missing="" cluster emulator_started rebuild_ended rebuild_state
  listed=$(emulator_clusters) || fail "could not list the emulator's EKS clusters; is $EMULATOR_UNIT running?"
  for cluster in $STAGING_CLUSTERS; do
    grep -qxF "$cluster" <<<"$listed" || missing+=" $cluster"
  done
  [[ -z "$missing" ]] && return 0
  rebuild_state=$($SYSTEMCTL show --property=ActiveState --value "$REBUILD_UNIT") && [[ -n "$rebuild_state" ]] \
    || fail "could not read the ActiveState of $REBUILD_UNIT (got '${rebuild_state:-}')"
  [[ "$rebuild_state" == inactive || "$rebuild_state" == failed ]] \
    || fail "${1:0:7}: the EKS clusters$missing are gone and $REBUILD_UNIT is $rebuild_state: a deploy runs only under /run/loop-runtime-staging-platform.lock, which a running rebuild holds, so this run was started without it"
  emulator_started=$(monotonic ActiveEnterTimestampMonotonic "$EMULATOR_UNIT")
  rebuild_ended=$(monotonic ExecMainExitTimestampMonotonic "$REBUILD_UNIT")
  (( emulator_started > 0 )) || fail "${1:0:7}: the EKS clusters$missing are gone and $EMULATOR_UNIT has not started this boot"
  if (( emulator_started <= rebuild_ended )); then
    status "$1" failure "clusters still gone after the last rebuild:$missing"
    fail "${1:0:7}: the EKS clusters$missing are still gone after the last rebuild, which ended after $EMULATOR_UNIT started; see the rebuild log in $LOGS"
  fi
  log "${1:0:7}: the EKS clusters$missing are gone, and $EMULATOR_UNIT started after the last rebuild ended, as after a restart of it or of the host: starting $REBUILD_UNIT"
  status "$1" failure "staging lost its clusters (emulator or host restart); rebuild started"
  $SYSTEMCTL start --no-block "$REBUILD_UNIT" || fail "could not start $REBUILD_UNIT"
  exit 0
}

sha=$(git ls-remote "$REMOTE" "refs/heads/$BRANCH" | cut -f1)
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || fail "no head for $BRANCH on $REMOTE (got '$sha')"
short=${sha:0:7}
ensure_clusters "$sha"
if [[ -f "$STATE_DIR/handled" && "$(<"$STATE_DIR/handled")" == "$sha" ]]; then
  if validation_missing "$sha"; then
    log "$short was deployed and has no staging/validate; handing it to its validation"
    hand_to_validation "$sha"
    exit 0
  fi
  log "$short already handled"
  exit 0
fi

# The artifacts run of the commit: wait while it runs, refuse the commit when it failed.
runs=$(github "$GITHUB_API/repos/$REPO/actions/runs?head_sha=$sha&event=push&per_page=50") \
  || fail "could not list the workflow runs of $short"
# The run is recognised by its name or by its workflow file: a forge that lists runs
# without a name still reports the file, as "release-artifacts.yml@<ref>".
run=$(jq -c '[.workflow_runs[] | select(.name == "artifacts" or ((.path // "") | test("(^|/)release-artifacts\\.yml(@|$)")))] | sort_by(.created_at) | last // empty' <<<"$runs")
if [[ -z "$run" ]]; then
  committed=$(github "$GITHUB_API/repos/$REPO/commits/$sha" | jq -r '.commit.committer.date') \
    || fail "could not read commit $short"
  age=$(( $(date -u +%s) - $(date -u -d "$committed" +%s) ))
  if (( age < RUN_GRACE_SECONDS )); then
    log "$short has no artifacts run yet (${age}s old); waiting"
    exit 0
  fi
  log "$short has no artifacts run after ${age}s: deploying the images it already has"
else
  case "$(jq -r '.status' <<<"$run")/$(jq -r '.conclusion' <<<"$run")" in
    completed/success) ;;
    completed/*)
      attempt="$sha $(jq -r '"\(.id)/\(.run_attempt // 1)"' <<<"$run")"
      if [[ -f "$STATE_DIR/failed-build" && "$(<"$STATE_DIR/failed-build")" == "$attempt" ]]; then
        log "$short: the artifacts run still failed; re-run it to deploy"
        exit 0
      fi
      status "$sha" failure "artifacts $(jq -r '.conclusion' <<<"$run"): not deployed"
      echo "$attempt" >"$STATE_DIR/failed-build"
      log "$short: the artifacts run did not succeed; not deployed"
      exit 0 ;;
    *)
      log "$short: artifacts run $(jq -r '.id' <<<"$run") is $(jq -r '.status' <<<"$run"); waiting"
      exit 0 ;;
  esac
fi

if [[ ! -d "$CHECKOUT/.git" ]]; then
  git clone --quiet "$REMOTE" "$CHECKOUT"
fi
git -C "$CHECKOUT" fetch --quiet origin "$BRANCH"
git -C "$CHECKOUT" switch --quiet --detach "$sha"

# The timer runs a copy of this script that `task staging:deploy-timer` installed, and no
# deploy updates that copy. The commit's own script deploys it instead, so a change to
# this file takes effect with the commit that makes it. Once: the copy it hands over to
# does not hand over again, even if develop moved meanwhile.
own="$CHECKOUT/infra/staging/deploy.sh"
if [[ -z "${DEPLOY_HANDED_OVER:-}" && -f "$own" ]] && ! cmp -s "$own" "${BASH_SOURCE[0]}"; then
  log "$short: running the commit's own deploy.sh"
  DEPLOY_HANDED_OVER=1 exec bash "$own" "$@"
fi

# The rebuild and the alarms run installed copies too, and nothing else updates them (#295).
# Each is replaced through a temporary file in the same directory, so a run that starts
# meanwhile reads either the old copy or the new one.
if [[ -d "$HOST_SCRIPTS_DIR" ]]; then
  # deploy.sh too: the copy the timer runs checks a handled head for a missing validation
  # before it hands over to the commit's own script (validation_missing).
  for script in github-token.sh rebuild.sh alarm.sh validate-deployed.sh deploy.sh; do
    from="$CHECKOUT/infra/staging/$script"
    to="$HOST_SCRIPTS_DIR/$script"
    [[ -f "$from" ]] || continue
    cmp -s "$from" "$to" && continue
    install -m 0755 "$from" "$to.new"
    mv -f "$to.new" "$to"
    log "$short: installed the commit's $script"
  done
fi

status "$sha" pending "deploying $short"

# The pins: the previous deploy's, else the ones in git, then what this commit published.
pins="$STATE_DIR/images.json"
yq -o json '.platformImages.tags' "$CHECKOUT/infra/helmfile/environments/staging.yaml" >"$STATE_DIR/git-pins.json"
if [[ ! -f "$pins" ]]; then
  cp "$STATE_DIR/git-pins.json" "$pins"
fi
if [[ -n "$REGISTRY_AUTH_FILE" ]]; then
  [[ -r "$REGISTRY_AUTH_FILE" ]] || fail "no registry credential at $REGISTRY_AUTH_FILE: write user:password there"
fi
# The pin search reads the registry for every engine image and every develop commit from the
# head back to the running tag's: 261 reads on 2026-12-28, one at a time and each with a new
# pull token, about two minutes of every deploy. Each image now gets one token, and the reads
# run side by side, PIN_SEARCH_JOBS at once (#1853).
#
# pull_token <image>: writes the Authorization header of a pull token for the image's
# repository to a private file and prints its path, so that the token never reaches a process
# list. The token is anonymous unless DEPLOY_REGISTRY_AUTH_FILE names a credential, which curl
# reads from a config on stdin.
pin_search_dir=$(mktemp -d)
trap 'rm -rf "$pin_search_dir"' EXIT
pull_token() {
  local token header="$pin_search_dir/$1.header" url="$REGISTRY_TOKEN_URL?scope=repository:$IMAGE_NAMESPACE/$1:pull&service=$REGISTRY_SERVICE"
  if [[ -n "$REGISTRY_AUTH_FILE" ]]; then
    token=$(printf 'user = "%s"\n' "$(<"$REGISTRY_AUTH_FILE")" | curl -fsS --max-time 30 --config - "$url" | jq -r '.token') || return 1
  else
    token=$(curl -fsS --max-time 30 "$url" | jq -r '.token') || return 1
  fi
  (umask 077 && printf 'Authorization: Bearer %s\n' "$token" >"$header") || return 1
  echo "$header"
}
# probe <image> <commit> <header file>: prints "<image> <commit>" when the registry has
# develop-<commit:0:7>. A tag it does not have answers 404; any other answer is logged and
# counts as not published, as before.
probe() {
  local code
  code=$(curl -sS --max-time 30 -o /dev/null -w '%{http_code}' -I -H @"$3" \
    -H "Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json" \
    "$REGISTRY/v2/$IMAGE_NAMESPACE/$1/manifests/develop-${2:0:7}") || code="no answer"
  case "$code" in
    200) echo "$1 $2" ;;
    404) ;;
    *) printf '%s staging-deploy: %s: develop-%s: the registry answered %s; not taken as published\n' "$(date -u +%FT%TZ)" "$1" "${2:0:7}" "$code" >&2 ;;
  esac
}
export -f probe
export REGISTRY IMAGE_NAMESPACE
# search_builds <image>...: for each image, the develop commits (first parent) from the head
# back to the commit of its running tag, read from $next, are probed all together, and
# "<image> develop-<sha7>" is printed for the newest one the registry has. An image with no
# newer build prints nothing.
search_builds() {
  local image running header commit
  : >"$pin_search_dir/candidates"
  for image in "$@"; do
    running=$(jq -r --arg image "$image" '.[$image] // ""' <<<"$next")
    running=${running#develop-}
    header=$(pull_token "$image") || { log "$image: no pull token; its pin stays"; continue; }
    while read -r commit; do
      [[ -n "$running" && "$commit" == "$running"* ]] && break
      echo "$image $commit $header" >>"$pin_search_dir/candidates"
    done < <(git -C "$CHECKOUT" rev-list --first-parent --max-count="$PIN_SEARCH_DEPTH" "$sha")
  done
  # Each found line is shorter than PIPE_BUF, so lines of parallel probes do not interleave.
  xargs -r -P "$PIN_SEARCH_JOBS" -L 1 bash -c 'probe "$@"' _ <"$pin_search_dir/candidates" >"$pin_search_dir/found"
  for image in "$@"; do
    while read -r _ commit _; do
      if grep -qxF "$image $commit" "$pin_search_dir/found"; then
        echo "$image develop-${commit:0:7}"
        break
      fi
    done < <(grep "^$image " "$pin_search_dir/candidates")
  done
}
# newer_pin <git tag> <running tag>: whether the git pin names a develop commit that
# descends from the running tag's, so a pull request that moves the pin brings an image
# forward that no build within PIN_SEARCH_DEPTH would.
newer_pin() {
  local pinned running
  pinned=$(git -C "$CHECKOUT" rev-parse --verify --quiet "${1#develop-}^{commit}") || return 1
  running=$(git -C "$CHECKOUT" rev-parse --verify --quiet "${2#develop-}^{commit}") || return 1
  [[ "$pinned" != "$running" ]] && git -C "$CHECKOUT" merge-base --is-ancestor "$running" "$pinned"
}
next=$(cat "$pins")
engine_images=()
for image in $(jq -r 'keys[]' "$STATE_DIR/git-pins.json"); do
  [[ " $EXTERNAL_IMAGES " == *" $image "* ]] || engine_images+=("$image")
done
builds=$(search_builds "${engine_images[@]}")
for image in $(jq -r 'keys[]' "$STATE_DIR/git-pins.json"); do
  running=$(jq -r --arg image "$image" '.[$image] // ""' <<<"$next")
  pinned=$(jq -r --arg image "$image" '.[$image] // ""' "$STATE_DIR/git-pins.json")
  build=$(awk -v image="$image" '$1 == image { print $2 }' <<<"$builds")
  if [[ " $EXTERNAL_IMAGES " == *" $image "* ]]; then
    next=$(jq --arg image "$image" --arg tag "$pinned" '.[$image] = $tag' <<<"$next")
  elif [[ -n "$build" ]]; then
    log "$image: $build"
    next=$(jq --arg image "$image" --arg tag "$build" '.[$image] = $tag' <<<"$next")
  elif [[ -z "$running" ]] || newer_pin "$pinned" "$running"; then
    [[ -n "$running" ]] && log "$image: $pinned, the git pin newer than $running"
    next=$(jq --arg image "$image" --arg tag "$pinned" '.[$image] = $tag' <<<"$next")
  fi
done
jq '{platformImages: {tags: .}}' <<<"$next" >"$STATE_DIR/state-values.json"
# The builds this deploy found are remembered whether or not it succeeds. A failed deploy
# did not run them, but they are still the newest builds, and the next deploy searches
# from them: a failure that outlasts PIN_SEARCH_DEPTH commits would otherwise leave every
# later deploy on the pins of the last good one (#1823).
echo "$next" >"$pins"

# stamp: each line of its input with the UTC time it was read, so the deploy log says which
# step of a seven minute deploy the time goes to. printf's own clock, not a date per line.
stamp() {
  local line
  export TZ=UTC
  while IFS= read -r line || [[ -n "$line" ]]; do
    printf '%(%H:%M:%S)T %s\n' -1 "$line"
  done
}

# keep_previous_log <file>: what infra/staging/keep-previous-log.sh does, which validate.sh runs.
# This copy is inline because the timer runs an installed deploy.sh, away from the checkout's
# scripts, whenever the commit did not change it.
keep_previous_log() {
  local file="$1" kept target n=1
  [[ -s "$file" ]] || return 0
  kept="${file%.log}.$(date -u -r "$file" +%Y%m%dT%H%M%SZ)"
  target="$kept.log"
  while [[ -e "$target" ]]; do
    n=$((n + 1))
    target="$kept-$n.log"
  done
  mv -- "$file" "$target"
}

deploy_log="$LOGS/$sha.log"
# A round of the same commit after the rebuild truncated the log of the one before it.
keep_previous_log "$deploy_log"
# Created private before anything writes to it: systemd runs this with umask 022,
# and the log holds the output of the whole bring-up (#633).
install -m 600 /dev/null "$deploy_log"
log "deploying $short (log: $deploy_log)"
# STAGING_RELEASE_STATE: the platform task syncs only the releases whose inputs changed since
# this host last synced them (infra/staging/sync-changed.sh). The rebuild passes none.
if (cd "$CHECKOUT" && STAGING_STATE_VALUES="$STATE_DIR/state-values.json" STAGING_RELEASE_STATE="$STATE_DIR/releases" \
  $PLATFORM_CMD) 2>&1 | stamp >"$deploy_log"; then
  echo "$sha" >"$STATE_DIR/handled"
  # The edge trusts a copy of the emulator's CA and holds the route token, the cells' origins
  # and the load balancer of the rebuild that set it up. The nightly rebuild runs
  # `task staging:edge` after the platform, so a rebuild whose platform failed left the edge on
  # the previous emulator, and every page of staging answered 502 while deploys succeeded
  # (#383). A CA that differs from the emulator's means exactly that: the edge is set up again.
  # An edge set up before the edge resolver existed has none, and the commit's Caddyfile asks
  # it: that edge is set up again too.
  edge_stale=""
  if [[ -f "$EDGE_ORIGIN_CA" && -f "$EMULATOR_CA" ]] && ! cmp -s "$EDGE_ORIGIN_CA" "$EMULATOR_CA"; then
    edge_stale="the edge trusts a previous emulator's CA"
  elif [[ -f "$CHECKOUT/infra/staging/edge/resolver.sh" && ! -f "$EDGE_RESOLVER_UNIT" ]]; then
    edge_stale="the edge has no edge resolver"
  fi
  if [[ -n "$edge_stale" ]]; then
    log "$short: $edge_stale; setting the edge up again"
    if ! (cd "$CHECKOUT" && $EDGE_SETUP_CMD) >>"$deploy_log" 2>&1; then
      status "$sha" failure "the edge could not be set up again"
      fail "$short: the edge could not be set up again after a rebuild; see $deploy_log"
    fi
  fi
  # The edge resolver is the commit's: its code may have changed with it. resolver.sh
  # replaces and restarts it only when it changed, and ends once it has read the routes store.
  if [[ -f "$CHECKOUT/infra/staging/edge/resolver.sh" ]]; then
    if ! ${EDGE_RESOLVER_CMD:-bash $CHECKOUT/infra/staging/edge/resolver.sh} "$CHECKOUT" >>"$deploy_log" 2>&1; then
      status "$sha" failure "the edge resolver did not start"
      fail "$short: the edge resolver did not start; see $deploy_log"
    fi
  fi
  # The edge runs on this host, outside the clusters, and only `task staging:edge` set it
  # up. A commit that changed its Caddyfile was validated against the previous one (#317),
  # so the commit's Caddyfile is applied here; the rest of the edge (edge.env, the
  # certificate) comes from the rebuild and stays with that task.
  edge="$CHECKOUT/infra/staging/edge/Caddyfile"
  if [[ -f "$edge" && -f "$EDGE_CADDYFILE" ]] && ! cmp -s "$edge" "$EDGE_CADDYFILE"; then
    log "$short: applying the commit's edge Caddyfile"
    if ! ${EDGE_APPLY_CMD:-bash $CHECKOUT/infra/staging/edge/apply-caddyfile.sh} "$edge" >>"$deploy_log" 2>&1; then
      status "$sha" failure "the edge Caddyfile did not apply"
      fail "$short: the edge Caddyfile did not apply; the edge keeps the previous one; see $deploy_log"
    fi
  fi
  # The public database entry also runs on this host, and the platform it sends connections
  # to (the database proxy) just changed with this commit, so a changed entry is applied now
  # rather than at the nightly rebuild. db-entry.sh checks its HAProxy configuration before it
  # replaces the running one.
  entry_changed=false
  for name in db-entry.sh db-entry.nft; do
    if [[ -f "$CHECKOUT/infra/staging/edge/$name" ]] && ! cmp -s "$CHECKOUT/infra/staging/edge/$name" "$DB_ENTRY_DIR/$name"; then
      entry_changed=true
    fi
  done
  if $entry_changed; then
    log "$short: applying the commit's database entry"
    if ! (cd "$CHECKOUT" && $DB_ENTRY_APPLY_CMD) >>"$deploy_log" 2>&1; then
      status "$sha" failure "the database entry did not apply"
      fail "$short: the database entry did not apply; see $deploy_log"
    fi
  fi
  # The metrics store runs on a host of its own, outside the platform sync and the rebuild. A
  # merged rule was evaluated there only once somebody ran install.sh, and nothing said so
  # (#599). Sent on every deploy, so the store never keeps another commit's rules.
  if [[ -z "$METRICS_STORE_CMD" ]]; then
    if [[ ! -f "$CHECKOUT/infra/staging/metrics-store/push-rules.sh" ]]; then
      status "$sha" failure "the commit has no script to load its alert rules"
      fail "$short has no infra/staging/metrics-store/push-rules.sh; its alert rules were not loaded"
    fi
    METRICS_STORE_CMD="env RETRY_PAUSE_SECONDS=10 bash $CHECKOUT/infra/staging/retry.sh bash $CHECKOUT/infra/staging/metrics-store/push-rules.sh"
  fi
  log "$short: loading the commit's alert rules into the metrics store"
  if ! (cd "$CHECKOUT" && $METRICS_STORE_CMD) >>"$deploy_log" 2>&1; then
    status "$sha" failure "the metrics store did not load the alert rules"
    fail "$short: the metrics store did not load the commit's alert rules; see $deploy_log"
  fi
  status "$sha" success "deployed $short"
  log "$short deployed"
  hand_to_validation "$sha"
else
  code=$?
  echo "$sha" >"$STATE_DIR/handled"
  # A rollout that did not finish (infra/staging/rollout-check.sh) is named in the status,
  # which is where a red deploy is seen first (#431). GitHub takes 140 characters.
  stuck=$(grep -m1 -o 'rollout-check: .* not ready: .*' "$deploy_log" | sed 's/^rollout-check: //' || true)
  if [[ -n "$stuck" ]]; then
    status "$sha" failure "$(cut -c1-140 <<<"$stuck")"
    fail "$short: $stuck; see $deploy_log"
  fi
  status "$sha" failure "task staging:platform exited $code"
  fail "$short: task staging:platform exited $code; see $deploy_log"
fi
