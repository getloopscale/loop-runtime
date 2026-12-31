#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# batch-proof.sh <sha>
#
# Proves the head of a batch on staging before its merge, and posts the result as the
# staging/batch-proof status of the commit. A batch used to reach staging only after its merge,
# and a red official round then cost 4h45 at the median of 2026-12-25 to 2026-12-31.
#
# The images the batch changed since the commit staging runs are those
# .github/scripts/dev_images.py picks, as dev-image.yml does for a push to dev/**. The ones
# dev-loop.sh can swap (api, cell-operator, tenant-operator) must be published as dev-<sha7> by
# dev-image.yml: the proof waits up to BATCH_PROOF_IMAGE_WAIT_SECONDS (default 900) for them.
# dev-loop.sh then runs its "impact" round: validate.sh picks the journey groups the batch's paths
# reach and runs them side by side on the dev images, with the batch's own journeys and scripts.
#
# The status is success only when the journeys passed and everything the batch changed was on
# staging. A batch that also changes an image dev-loop.sh cannot swap, a chart or a helmfile is
# not proven by the dev cell, which renders no chart: its status is error, naming what stayed off
# staging, even when its journeys pass. Failed journeys are failure. The official validate of
# develop is unchanged by this: it still closes a slice.
#
# Run on the staging host as root, from a checkout of loop-runtime: the round takes the platform
# lock shared, as every dev-loop.sh round does.
set -euo pipefail

[[ $# -eq 1 && "$1" =~ ^[0-9a-f]{40}$ ]] || { echo "usage: $0 <full sha of the batch's head>" >&2; exit 2; }
sha="$1" short="${1:0:7}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
dev_loop="${BATCH_PROOF_DEV_LOOP:-$here/dev-loop.sh}"
dev_images="$here/../../.github/scripts/dev_images.py"
checkout="${BATCH_PROOF_DEPLOY_CHECKOUT:-/var/lib/loop-runtime-staging/deploy/checkout}"
deploy_state="${BATCH_PROOF_DEPLOY_STATE:-/var/lib/loop-runtime-staging/deploy}"
repo_url="${BATCH_PROOF_REPO:-https://github.com/getloopscale/loop-runtime.git}"
github_api="${BATCH_PROOF_GITHUB_API:-https://api.github.com}"
github_repo="${BATCH_PROOF_GITHUB_REPO:-getloopscale/loop-runtime}"
github_token_cmd="${BATCH_PROOF_GITHUB_TOKEN_CMD:-/usr/local/lib/loop-runtime-staging/github-token.sh}"
registry="${BATCH_PROOF_REGISTRY:-ghcr.io/getloopscale}"
image_wait="${BATCH_PROOF_IMAGE_WAIT_SECONDS:-900}"
# The images dev-loop.sh swaps, by the component it names them with.
declare -A component=([loopruntime-api]=api [loopruntime-cell-operator]=cell-operator [loopruntime-tenant-operator]=tenant-operator)

say() { printf 'batch-proof: %s\n' "$*"; }

# post <state> <description>: the staging/batch-proof status of the batch's head.
post() {
  local token body
  token=$(GITHUB_APP_FALLBACK_TOKEN_FILE=/etc/loop-runtime-staging/github-status-token bash "$github_token_cmd") ||
    { say "no GitHub token from $github_token_cmd to post $1"; return 1; }
  body=$(python3 -I -c 'import json, sys; print(json.dumps({"state": sys.argv[1], "description": sys.argv[2][:140], "context": "staging/batch-proof"}))' "$1" "$2")
  curl -fsS --max-time 30 -H @<(printf 'Authorization: Bearer %s\n' "$token") -H "Accept: application/vnd.github+json" \
    -H "Content-Type: application/json" -X POST "$github_api/repos/$github_repo/statuses/$sha" -d "$body" >/dev/null ||
    { say "could not post staging/batch-proof $1 on $short"; return 1; }
  say "staging/batch-proof $1: $2"
}

published() {
  local repo="${registry#ghcr.io/}/$1" token
  token=$(curl -fsS "https://ghcr.io/token?scope=repository:${repo}:pull" | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["token"])') || return 1
  curl -fsS -o /dev/null -H @<(printf 'Authorization: Bearer %s\n' "$token") \
    -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
    "https://ghcr.io/v2/${repo}/manifests/dev-${short}"
}

work="$(mktemp -d /var/tmp/batch-proof.XXXXXX 2>/dev/null || mktemp -d)"
trap 'rm -rf "$work"' EXIT
git clone --quiet --no-checkout --shared "$checkout" "$work/src"
git -C "$work/src" fetch --quiet "$repo_url" "$sha"
git -C "$work/src" -c advice.detachedHead=false checkout --quiet "$sha"
base=$(<"$deploy_state/handled")
if ! git -C "$work/src" merge-base --is-ancestor "$base" "$sha"; then
  post error "$short does not hold ${base:0:7}, the develop commit staging runs: rebase the batch on develop" || true
  exit 2
fi

# What the batch changed: the images dev_images.py picks against the commit staging runs, and the
# paths the dev cell cannot put on staging.
git -C "$work/src" update-ref refs/remotes/origin/develop "$base"
# dev_images.py exits 1 both when nothing changed and when it cannot read its lists: only the
# first means no image, and anything else stops the proof rather than run on staging's images.
picked=0
(cd "$work/src" && python3 -I "$dev_images") >"$work/images.out" 2>"$work/images.err" || picked=$?
images=""
if (( picked == 0 )); then
  images=$(sed -n 's/^images=//p' "$work/images.out" | python3 -I -c 'import json, sys; [print(i["image"]) for i in json.load(sys.stdin)]')
elif ! grep -q 'nothing to build' "$work/images.err"; then
  post error "the images $short changed could not be read: $(tail -n 1 "$work/images.err")" || true
  exit 1
fi
components=() off=()
while read -r image; do
  [[ -n "$image" ]] || continue
  if [[ -n "${component[$image]:-}" ]]; then components+=("${component[$image]}"); else off+=("$image"); fi
done <<<"$images"
while read -r dir; do
  [[ -z "$dir" ]] || off+=("$dir")
done < <(git -C "$work/src" diff --name-only "$base" "$sha" | grep -oE '^(charts|infra/helmfile)/' | sort -u | sed 's|/$||')
say "changed since ${base:0:7}: swapped ${components[*]:-nothing}; off staging: ${off[*]:-nothing}"

post pending "proving $short on the dev cell: ${components[*]:-no image}, journey groups by impact since ${base:0:7}"

deadline=$(( $(date +%s) + image_wait ))
for c in "${!component[@]}"; do
  [[ " ${components[*]} " == *" ${component[$c]} "* ]] || continue
  until published "$c"; do
    if (( $(date +%s) >= deadline )); then
      post error "$registry/$c:dev-$short is not published (dev-image.yml): push $short to a dev/ branch" || true
      exit 1
    fi
    sleep 15
  done
done

round_out="$work/round.out"
code=0
bash "$dev_loop" "$sha" impact "${components[@]}" 2>&1 | tee "$round_out" || code=$?
round_log=$(grep -oE 'journey impact exit [0-9]+; log .*' "$round_out" | tail -n 1 | sed 's/.*; log //') || round_log=""
scope=$(grep -m1 -oE 'this round runs .*' "$round_log" 2>/dev/null | sed 's/^this round runs //') || scope=""
scope="${scope:-the groups validate.sh picked}"
if (( code != 0 )); then
  post failure "journeys failed on the dev cell ($scope); round log $round_log on the staging host" || true
  exit 1
fi
if (( ${#off[@]} > 0 )); then
  post error "journeys passed ($scope), but not proven: ${off[*]} stayed off staging" || true
  exit 3
fi
post success "$scope passed on the dev cell with ${components[*]:-no image swapped}"
