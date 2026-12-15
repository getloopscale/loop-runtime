#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# github-token.sh: prints a token for the staging host's GitHub calls, and nothing else on
# stdout. The token is an installation token of the staging GitHub App
# (loopscale-staging-deploy): its calls count against the App's own rate limit, where a
# personal token shared its owner's 5,000 calls an hour with everything else that person
# ran, and the deploy of 2901b88 failed with 403 when they ran out.
#
# The token is minted with a JWT signed with the App's key (RS256, valid for nine minutes,
# issued a minute in the past for clock drift) and kept in GITHUB_APP_TOKEN_CACHE, mode
# 0600, until five minutes before it expires; an hour is GitHub's lifetime for it. A lock
# on the cache keeps two scripts from minting at once.
#
# Without the App's configuration, or when GitHub refuses the App, the token in
# GITHUB_APP_FALLBACK_TOKEN_FILE is printed instead, with a warning on stderr when the App
# was refused. Called as `github-token.sh credential get` it is a git credential helper and
# answers in git's format; git's other requests, store and erase, do nothing. Neither the key, the JWT nor a token ever reaches stderr or a command line.
#
#   GITHUB_APP_CONFIG               {"app_id", "installation_id", "private_key_file"}; set
#                                   empty, no App (a forge other than GitHub)
#   GITHUB_APP_API                  the API that issues the token (https://api.github.com)
#   GITHUB_APP_TOKEN_CACHE          where the token is kept between calls
#   GITHUB_APP_FALLBACK_TOKEN_FILE  a token to use without the App; empty, none
set -euo pipefail

CONFIG="${GITHUB_APP_CONFIG-/etc/loop-runtime-staging/github-deploy-app.json}"
API="${GITHUB_APP_API:-https://api.github.com}"
CACHE="${GITHUB_APP_TOKEN_CACHE:-/run/loop-runtime-staging/github-app-token.json}"
FALLBACK="${GITHUB_APP_FALLBACK_TOKEN_FILE:-}"
MODE="${1:-}"

# print_token: copies a token from stdin to stdout, as git asks for it when git is the caller.
print_token() {
  if [[ "$MODE" == credential ]]; then
    printf 'username=x-access-token\npassword='
    cat
    printf '\n'
  else
    cat
  fi
}
[[ "$MODE" != credential || "${2:-}" == get ]] || exit 0

# A cached token closer than this to its expiry is replaced.
MARGIN_SECONDS=300

warn() { printf 'github-token: %s\n' "$*" >&2; }

# fallback <reason>: the fallback token, or a failure naming <reason>.
fallback() {
  if [[ -n "$FALLBACK" && -r "$FALLBACK" ]]; then
    [[ -z "$1" ]] || warn "$1; using the token in $FALLBACK"
    tr -d '[:space:]' <"$FALLBACK" | print_token
    exit 0
  fi
  warn "${1:-no App configuration at $CONFIG} and no fallback token"
  exit 1
}

[[ -n "$CONFIG" && -r "$CONFIG" ]] || fallback ""

umask 077
mkdir -p "$(dirname "$CACHE")"
exec 9>"$CACHE.lock"
flock 9

now=$(date -u +%s)
if [[ -s "$CACHE" ]]; then
  expires=$(jq -r '.expires_at // empty' "$CACHE" 2>/dev/null || true)
  if [[ -n "$expires" ]] && (( $(date -u -d "$expires" +%s) - now > MARGIN_SECONDS )); then
    jq -j '.token' "$CACHE" | print_token
    exit 0
  fi
fi

app_id=$(jq -er '.app_id' "$CONFIG") || fallback "no app_id in $CONFIG"
installation=$(jq -er '.installation_id' "$CONFIG") || fallback "no installation_id in $CONFIG"
key=$(jq -er '.private_key_file' "$CONFIG") || fallback "no private_key_file in $CONFIG"
[[ -r "$key" ]] || fallback "cannot read the App key at $key"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
header=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url)
payload=$(printf '{"iat":%d,"exp":%d,"iss":"%s"}' $((now - 60)) $((now + 540)) "$app_id" | b64url)
signature=$(printf '%s.%s' "$header" "$payload" | openssl dgst -sha256 -sign "$key" | b64url) \
  || fallback "could not sign the App's JWT with $key"
printf 'Authorization: Bearer %s.%s.%s\n' "$header" "$payload" "$signature" >"$work/auth"

code=$(curl -sS --max-time 30 -o "$work/answer.json" -w '%{http_code}' -X POST -H @"$work/auth" \
  -H "Accept: application/vnd.github+json" -H "X-GitHub-Api-Version: 2022-11-28" \
  "$API/app/installations/$installation/access_tokens") || code=000
if [[ "$code" != 201 ]]; then
  fallback "GitHub answered HTTP $code for an installation token of App $app_id: $(jq -r '.message // empty' "$work/answer.json" 2>/dev/null | head -c 200)"
fi
jq -e '.token and .expires_at' "$work/answer.json" >/dev/null || fallback "GitHub's answer holds no token and expiry"
jq '{token, expires_at}' "$work/answer.json" >"$work/cache.json"
mv -f "$work/cache.json" "$CACHE"
jq -j '.token' "$CACHE" | print_token
