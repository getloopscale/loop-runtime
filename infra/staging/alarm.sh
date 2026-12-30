#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Staging's alarms, raised as issues on getloopscale/loop-runtime with the staging-alarm
# label, on GitHub or on the company forge (DEPLOY_GITHUB_API): the forge notifies the
# repository's watchers, and the issue keeps the history. One open issue per alarm;
# raising it again comments on it, and clearing it comments and closes it. The label must
# exist in the repository, on either forge.
#
#   alarm.sh raise <alarm> <summary> [details-file]
#   alarm.sh clear <alarm> <summary>
#   alarm.sh check-disk     raises or clears "disk" against DISK_LIMIT_PERCENT of /
#   alarm.sh check-tokens   raises or clears "token-expiry" for the host's GitHub tokens
#   alarm.sh check-openai-key  raises or clears "openai-key" for the OpenAI key the host issues
#                           to the platform; fails when OpenAI refuses it or the host has no
#                           key file (validate runs it)
#
# The "rebuild" alarm is also pushed to the phone through ntfy, straight from this host:
# Alertmanager holds every alert back while the rebuild runs
# (infra/staging/metrics-store/rules/staging-rebuild.yml).
#
# The token is an installation token of the staging GitHub App, which has Issues read and
# write (infra/staging/github-token.sh); without the App, the host's status token, with
# Issues read and write added.
set -euo pipefail

REPO="${DEPLOY_REPO:-getloopscale/loop-runtime}"
GITHUB_API="${DEPLOY_GITHUB_API:-https://api.github.com}"
TOKEN_FILE="${DEPLOY_STATUS_TOKEN_FILE:-/etc/loop-runtime-staging/github-status-token}"
DISK_PATH="${ALARM_DISK_PATH:-/}"
DISK_LIMIT_PERCENT="${ALARM_DISK_LIMIT_PERCENT:-80}"
# The GitHub tokens the host keeps: a file holds the token itself, or a JSON file holds it
# as "password" (ghcr-pull.json). GitHub caps their lifetime, so one of them always expires.
TOKEN_FILES="${ALARM_TOKEN_FILES:-$TOKEN_FILE /etc/loop-runtime-staging/ghcr-pull.json}"
TOKEN_WARN_DAYS="${ALARM_TOKEN_WARN_DAYS:-14}"
APP_CONFIG="${GITHUB_APP_CONFIG-/etc/loop-runtime-staging/github-deploy-app.json}"
# The keys a third party issues to the platform (infra/staging/platform-issued-keys.sh) and
# the API that tells whether OpenAI still takes its key.
ISSUED_KEYS_FILE="${PLATFORM_ISSUED_KEYS_FILE:-/etc/loop-runtime-staging/platform-issued-keys.json}"
OPENAI_KEY_NAME=data-plane-openai-api-key
OPENAI_API="${ALARM_OPENAI_API:-https://api.openai.com}"
NTFY_URL="${ALARM_NTFY_URL:-https://ntfy.sh}"
NTFY_TOPIC_FILE="${ALARM_NTFY_TOPIC_FILE:-/etc/loop-runtime-staging/ntfy-alert-topic}"
LABEL=staging-alarm
HOST="$(hostname)"

fail() { printf 'staging-alarm: error: %s\n' "$*" >&2; exit 1; }
# The token GitHub calls carry: an installation token of the staging GitHub App, minted or
# reused by github-token.sh beside this script; without the App, the token in TOKEN_FILE.
# It is read right before each call and reaches curl through a file descriptor, never
# the process list.
GITHUB_TOKEN_CMD="$(dirname "${BASH_SOURCE[0]}")/github-token.sh"
github_token() {
  GITHUB_APP_API="${GITHUB_APP_API:-$GITHUB_API}" GITHUB_APP_FALLBACK_TOKEN_FILE="$TOKEN_FILE" bash "$GITHUB_TOKEN_CMD"
}

# The body is JSON: GitHub reads it whatever the type says, but Gitea reads a body sent as
# curl -d's default form type as an empty form and answers 422.
github() {
  local token
  token=$(github_token) || return 1
  curl -fsS --max-time 30 -H @<(printf 'Authorization: Bearer %s\n' "$token") -H "Accept: application/vnd.github+json" \
    -H "Content-Type: application/json" -H "X-GitHub-Api-Version: 2022-11-28" "$@"
}

title_of() { printf 'staging alarm: %s' "$1"; }

# open_issue <alarm>: the number of the open issue of the alarm, or nothing.
open_issue() {
  github "$GITHUB_API/repos/$REPO/issues?state=open&labels=$LABEL&per_page=100" \
    | jq -r --arg title "$(title_of "$1")" '[.[] | select(.title == $title)][0].number // empty'
}

comment() {
  github -X POST "$GITHUB_API/repos/$REPO/issues/$1/comments" -d "$(jq -n --arg body "$2" '{body: $body}')" >/dev/null
}

# push <alarm> <summary>: sends it to the phone. Whoever knows the topic can read it, so it
# reaches curl through a file descriptor. A push that fails must not stop the issue.
push() {
  local topic
  if ! topic=$(tr -d '[:space:]' <"$NTFY_TOPIC_FILE" 2>/dev/null) || [[ -z "$topic" ]]; then
    echo "staging-alarm: no ntfy topic in $NTFY_TOPIC_FILE; the $1 alarm is not pushed" >&2
    return 0
  fi
  curl -fsS --max-time 30 -o /dev/null -K <(printf 'url = "%s/%s"\n' "$NTFY_URL" "$topic") \
    -H "Title: $(title_of "$1")" -H "Priority: high" --data-binary "$2" \
    || echo "staging-alarm: ntfy did not take the $1 alarm" >&2
}

raise() {
  local alarm=$1 summary=$2 details="" body number
  if [[ "$alarm" == rebuild ]]; then
    push "$alarm" "$summary"
  fi
  if [[ -n "${3:-}" && -f "$3" ]]; then
    details=$(tail -n 60 "$3")
  fi
  body=$(printf '%s\n\nHost: `%s`, %s\n' "$summary" "$HOST" "$(date -u +%FT%TZ)")
  if [[ -n "$details" ]]; then
    body=$(printf '%s\n\n<details><summary>Last lines of %s</summary>\n\n```\n%s\n```\n</details>\n' "$body" "$3" "$details")
  fi
  number=$(open_issue "$alarm")
  if [[ -n "$number" ]]; then
    comment "$number" "$body"
    echo "alarm $alarm: commented on #$number"
  else
    # The label goes on in a second call: GitHub takes label names on create, but Gitea's
    # create takes label ids and answers names with 422. Both take names on this one.
    number=$(github -X POST "$GITHUB_API/repos/$REPO/issues" \
      -d "$(jq -n --arg title "$(title_of "$alarm")" --arg body "$body" '{title: $title, body: $body}')" \
      | jq -r '.number')
    github -X POST "$GITHUB_API/repos/$REPO/issues/$number/labels" \
      -d "$(jq -n --arg label "$LABEL" '{labels: [$label]}')" >/dev/null
    echo "alarm $alarm: opened #$number"
  fi
}

clear_alarm() {
  local alarm=$1 summary=$2 number
  number=$(open_issue "$alarm")
  [[ -n "$number" ]] || return 0
  comment "$number" "$(printf 'Cleared: %s\n\nHost: `%s`, %s\n' "$summary" "$HOST" "$(date -u +%FT%TZ)")"
  github -X PATCH "$GITHUB_API/repos/$REPO/issues/$number" -d '{"state": "closed", "state_reason": "completed"}' >/dev/null
  echo "alarm $alarm: cleared #$number"
}

check_disk() {
  local used
  used=$(df --output=pcent "$DISK_PATH" | tail -n 1 | tr -dc '0-9')
  [[ -n "$used" ]] || fail "could not read the disk use of $DISK_PATH"
  if (( used > DISK_LIMIT_PERCENT )); then
    raise disk "$DISK_PATH is ${used}% full, above the ${DISK_LIMIT_PERCENT}% limit."
  else
    clear_alarm disk "$DISK_PATH is back to ${used}%."
  fi
}

# token_problem <file>: why the token in <file> needs renewing, or nothing. GitHub names a
# token's expiry in the github-authentication-token-expiration header of any API answer.
token_problem() {
  local file=$1 token headers expiry left_days
  if [[ "$file" == *.json ]]; then
    token=$(jq -r '.password // empty' "$file")
  else
    token=$(<"$file")
  fi
  [[ -n "$token" ]] || { printf '`%s` holds no token.' "$file"; return; }
  if ! headers=$(curl -fsS --max-time 30 -o /dev/null -D - -H "Authorization: Bearer $token" \
      -H "X-GitHub-Api-Version: 2022-11-28" "$GITHUB_API/rate_limit"); then
    printf 'GitHub rejected the token in `%s`.' "$file"
    return
  fi
  expiry=$(printf '%s' "$headers" | tr -d '\r' | sed -n 's/^github-authentication-token-expiration: *//Ip' | head -n 1)
  [[ -n "$expiry" ]] || return 0
  left_days=$(( ($(date -u -d "$expiry" +%s) - $(date -u +%s)) / 86400 ))
  if (( left_days <= TOKEN_WARN_DAYS )); then
    printf 'The token in `%s` expires on %s, in %d days.' "$file" "$expiry" "$left_days"
  fi
}

# app_problem: why the staging GitHub App gets no installation token, or nothing. The token
# is minted into a cache of its own, so a token minted a moment ago cannot hide a refusal.
app_problem() {
  local scratch answer
  scratch=$(mktemp -d)
  if ! GITHUB_APP_API="${GITHUB_APP_API:-$GITHUB_API}" GITHUB_APP_FALLBACK_TOKEN_FILE="" \
      GITHUB_APP_TOKEN_CACHE="$scratch/token.json" bash "$GITHUB_TOKEN_CMD" >/dev/null 2>"$scratch/stderr"; then
    answer=$(sed 's/^github-token: //' "$scratch/stderr" | head -n 1)
    printf 'The staging GitHub App (`%s`) got no installation token: %s' "$APP_CONFIG" "$answer"
  fi
  rm -rf "$scratch"
}

check_tokens() {
  local file problem problems="" app=""
  # With the App, the status token is only its fallback, and the host may have dropped it.
  if [[ -n "$APP_CONFIG" && -r "$APP_CONFIG" ]]; then
    app=1
    problem=$(app_problem)
    [[ -z "$problem" ]] || problems+="- $problem"$'\n'
  fi
  for file in $TOKEN_FILES; do
    [[ -n "$app" && "$file" == "$TOKEN_FILE" && ! -e "$file" ]] && continue
    if [[ ! -r "$file" ]]; then
      problems+="- \`$file\` is missing."$'\n'
      continue
    fi
    problem=$(token_problem "$file")
    [[ -z "$problem" ]] || problems+="- $problem"$'\n'
  done
  if [[ -n "$problems" ]]; then
    raise token-expiry "$(printf 'Renew these GitHub tokens (where each is used and its scopes: taskfiles/staging.yml):\n\n%s' "$problems")"
  else
    clear_alarm token-expiry "every GitHub token is valid for more than ${TOKEN_WARN_DAYS} days."
  fi
}

# check_openai_key: asks GET /v1/models whether OpenAI takes the platform's key. A 401 raises
# the alarm and fails with one line that names the refusal, the last one printed; a 200 clears
# it. Any other answer says nothing about the key: the check fails with the status and leaves
# the alarm alone. The key reaches curl through a file descriptor and is never printed.
check_openai_key() {
  local key code rejected missing
  if [[ ! -e "$ISSUED_KEYS_FILE" ]]; then
    # Without the file the platform keeps the seed's placeholder (platform-issued-keys.sh
    # tolerates that, for the hosts that need no key), and on staging the journeys that call
    # OpenAI fail with errors that never name the key.
    missing="No $ISSUED_KEYS_FILE, so $OPENAI_KEY_NAME is the seed's placeholder: write it (mode 0600) as {\"$OPENAI_KEY_NAME\": \"<key>\"} and run infra/staging/platform-issued-keys.sh loop-runtime/staging/platform."
    raise openai-key "$missing"
    echo "$missing" >&2
    return 1
  fi
  key=$(jq -er --arg name "$OPENAI_KEY_NAME" '.[$name] // empty' "$ISSUED_KEYS_FILE") \
    || fail "$ISSUED_KEYS_FILE holds no $OPENAI_KEY_NAME"
  code=$(curl -sS --max-time 30 -o /dev/null -w '%{http_code}' \
    -H @<(printf 'Authorization: Bearer %s\n' "$key") "$OPENAI_API/v1/models") || code=${code:-000}
  case "$code" in
    200)
      clear_alarm openai-key "OpenAI takes $OPENAI_KEY_NAME again."
      ;;
    401)
      rejected="OpenAI key rejected (401): put a new $OPENAI_KEY_NAME in $ISSUED_KEYS_FILE and run infra/staging/platform-issued-keys.sh loop-runtime/staging/platform."
      raise openai-key "$rejected"
      echo "$rejected" >&2
      return 1
      ;;
    *)
      fail "OpenAI answered HTTP $code to GET /v1/models, which says nothing about $OPENAI_KEY_NAME"
      ;;
  esac
}

case "${1:-}" in
  raise) [[ $# -ge 3 ]] || fail "usage: alarm.sh raise <alarm> <summary> [details-file]"; raise "$2" "$3" "${4:-}" ;;
  clear) [[ $# -ge 3 ]] || fail "usage: alarm.sh clear <alarm> <summary>"; clear_alarm "$2" "$3" ;;
  check-disk) check_disk ;;
  check-tokens) check_tokens ;;
  check-openai-key) check_openai_key ;;
  *) fail "usage: alarm.sh raise|clear|check-disk|check-tokens|check-openai-key ..." ;;
esac
