#!/usr/bin/env bash
# pr-bot-ready.sh <what>: tells a workflow job whether the PR bot's GitHub App can be used.
#
# The jobs that open pull requests themselves run in the pr-bot environment, which holds the
# App's key. A job cannot be skipped on an environment's secret, so its first step runs this
# and every later step waits for ready=true. Without the credential the job passes with a
# warning that names what is missing, in the run's summary and as an annotation.
#
# Reads PR_BOT_APP_CLIENT_ID (the variable's value) and PR_BOT_APP_KEY_SET ("true" when the
# secret PR_BOT_APP_PRIVATE_KEY is set; the key itself never reaches this script). Writes
# ready=true|false to $GITHUB_OUTPUT.
set -euo pipefail

what=${1:?usage: pr-bot-ready.sh <what the bot would open>}
: "${GITHUB_OUTPUT:?GITHUB_OUTPUT is not set}"

missing=()
[ -n "${PR_BOT_APP_CLIENT_ID:-}" ] || missing+=("the variable PR_BOT_APP_CLIENT_ID")
[ "${PR_BOT_APP_KEY_SET:-}" = "true" ] || missing+=("the secret PR_BOT_APP_PRIVATE_KEY")

if [ "${#missing[@]}" -eq 0 ]; then
  echo "ready=true" >>"$GITHUB_OUTPUT"
  exit 0
fi

list=$(printf '%s and ' "${missing[@]}")
list=${list% and }
message="Skipped ${what}: the pr-bot environment has no ${list}."
echo "ready=false" >>"$GITHUB_OUTPUT"
echo "::warning title=PR bot not configured::${message}"
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  printf '### PR bot not configured\n\n%s\n' "$message" >>"$GITHUB_STEP_SUMMARY"
fi
