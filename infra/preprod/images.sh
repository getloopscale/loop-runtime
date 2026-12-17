#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# images.sh
#
# Checks that the images preprod runs (platformImages of infra/helmfile/environments/preprod.yaml)
# are in GHCR, where their publish workflows push them under the first seven characters of the
# commit. Only the public ones: it reads GHCR as anyone can, and names the private ones it did not
# check.
#
# The images this repository builds must also be the newest builds, since staging's deploy.sh moves
# to those by itself and preprod's pins move by hand. "Newest" is up to the commit checked out, so
# run it on develop right before a round. infra/tests/unit compares the pins of the images other
# repositories build with staging's.
#
# The private ones are checked, and all of them are copied to the ECR the clusters pull from, by
# getloopscale/infra-live's preprod-images.yml. Never let this repository read those packages: it
# is public, and the token of a fork's pull request would read them too.
#
# With --update it moves each of those pins that is behind to the newest build, in place, and
# fails only on an image it cannot read. .github/workflows/preprod-image-pins.yml runs it after
# every publish on develop and opens the pull request with the change.
#
# With PREPROD_PINS_BASE_FILE, preprod.yaml as a pull request's base branch has it, the newest-build
# check covers only the pins the pull request moves: a newer build of an image it did not touch is
# for the pins pull request that follows every publish, not for this one (#739). Every pin must
# still exist.
#
# Needs oras and develop's whole history (.github/workflows/preprod-images.yml).
set -euo pipefail

update=0
case "${1:-}" in
  "") ;;
  --update) update=1 ;;
  *) printf 'usage: %s [--update]\n' "$0" >&2; exit 2 ;;
esac

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
environment="${PREPROD_ENVIRONMENT_FILE:-infra/helmfile/environments/preprod.yaml}"
# A package that is missing and one that is private answer alike, so the private ones are listed.
private=" loopconsole loopconsole-dashboard looprag loopguardrails loopprompt loopstore loopdatabases "

log() { printf 'preprod-images: %s\n' "$*" >&2; }

# <image> <GHCR tag>, one per line. loop-sandbox names its tags sha-, and publishes the files its
# microVMs boot from as a second image of the same commit.
pins="$(python3 - "$environment" <<'PY'
import sys, yaml
for image, commit in yaml.safe_load(open(sys.argv[1]))["platformImages"]["tags"].items():
    names = [image, "loopsandbox-firecracker"] if image == "loopsandbox" else [image]
    prefix = "sha" if image == "loopsandbox" else "develop"
    for name in names:
        print(name, f"{prefix}-{commit[:7]}")
PY
)"
[[ -n "$pins" ]] || { log "$environment pins no image"; exit 1; }

# base_pins: "<image> <commit>" per line from PREPROD_PINS_BASE_FILE, empty without it.
base_pins=""
if [[ -n "${PREPROD_PINS_BASE_FILE:-}" ]]; then
  base_pins="$(python3 - "$PREPROD_PINS_BASE_FILE" <<'PY'
import sys, yaml
for image, commit in ((yaml.safe_load(open(sys.argv[1])) or {}).get("platformImages") or {}).get("tags", {}).items():
    print(image, commit)
PY
)"
fi
# moved <image> <pinned sha7>: true without a base, or when the base pins the image elsewhere.
moved() {
  [[ -n "${PREPROD_PINS_BASE_FILE:-}" ]] || return 0
  local commit
  commit="$(awk -v i="$1" '$1 == i { print $2 }' <<<"$base_pins")"
  [[ "$commit" != "$2"* ]]
}

# newest_build <image> <pinned sha7>: the newest commit that has a build of the image, or nothing
# when the search reaches the pinned commit first. Only develop's own commits have builds, but the
# search walks every ancestor: on a branch that merged develop, the first parents skip them.
history="$(git rev-list HEAD)"
newest_build() {
  local tags commit
  tags="$(oras repo tags "ghcr.io/getloopscale/$1")" || return 1
  while read -r commit; do
    [[ "$commit" != "$2"* ]] || return 0
    if grep -qxF "develop-${commit:0:7}" <<<"$tags"; then
      echo "$commit"
      return 0
    fi
  done <<<"$history"
  log "$1 is pinned to $2, which is not in the history of this commit"
  return 1
}

# sources <image>: the paths a change of which makes .github/workflows/release-artifacts.yml build the
# image again, as git pathspecs. The filters are the FILTERS env of the plan's `set` step, which
# .github/scripts/artifacts_plan.py reads.
sources() {
  python3 - "$1" <<'PY'
import sys, yaml
workflow = yaml.safe_load(open(".github/workflows/release-artifacts.yml"))
for step in workflow["jobs"]["plan"]["steps"]:
    filters = (step.get("env") or {}).get("FILTERS")
    if filters:
        for path in yaml.safe_load(filters).get(sys.argv[1], []):
            print(":(glob)" + path)
        break
PY
}

# pin <image> <commit>: rewrites the image's line under platformImages.tags, keeping the rest of
# the file byte for byte.
pin() {
  python3 - "$environment" "$1" "$2" <<'PY'
import re, sys
path, image, commit = sys.argv[1:]
text = open(path).read()
pattern = re.compile(r'^(\s+' + re.escape(image) + r':\s*)"[0-9a-f]{40}"', re.M)
text, count = pattern.subn(lambda m: m.group(1) + '"' + commit + '"', text)
if count != 1:
    sys.exit(f"{path} pins {image} {count} times; expected once")
open(path, "w").write(text)
PY
}

found=0 missing=0 behind=0 updated=0 unchecked=()
while read -r image tag; do
  if failure="$(oras resolve "ghcr.io/getloopscale/$image:$tag" 2>&1 >/dev/null)"; then
    found=$((found + 1))
    [[ "$image" == loopruntime-* || "$image" == loopedge ]] || continue
    moved "$image" "${tag#develop-}" || continue
    newest="$(newest_build "$image" "${tag#develop-}")" || { behind=$((behind + 1)); continue; }
    [[ -z "$newest" ]] || {
      paths="$(sources "$image")" && [[ -n "$paths" ]] || { log "release-artifacts.yml names no sources of $image"; behind=$((behind + 1)); continue; }
      mapfile -t paths <<<"$paths"
      [[ -n "$(git diff --name-only "${tag#develop-}" "$newest" -- "${paths[@]}")" ]] || continue
      if (( update )); then
        pin "$image" "$newest"
        log "$image: pinned $newest in place of ${tag#develop-}"
        updated=$((updated + 1))
        continue
      fi
      log "$image is pinned to ${tag#develop-} and has a newer build: pin $newest"
      behind=$((behind + 1))
    }
  elif [[ "$private" == *" $image "* ]]; then
    unchecked+=("$image:$tag")
  else
    log "cannot read ghcr.io/getloopscale/$image:$tag: $failure"
    missing=$((missing + 1))
  fi
done <<<"$pins"

if (( ${#unchecked[@]} > 0 )); then
  {
    echo "### ${#unchecked[@]} private images were not checked"
    echo
    # shellcheck disable=SC2016 # Markdown, not a command
    printf -- '- `%s`\n' "${unchecked[@]}"
    echo
    echo "This repository cannot read them. Dispatch preprod-images.yml of getloopscale/infra-live, action check, with the commit of this change."
  } >> "${GITHUB_STEP_SUMMARY:-/dev/stderr}"
  echo "::warning title=Private images not checked::${#unchecked[@]} private images were not checked: ${unchecked[*]}. Check them with preprod-images.yml of getloopscale/infra-live"
fi
(( missing == 0 )) || { log "$missing pinned images cannot be read"; exit 1; }
(( behind == 0 )) || { log "$behind pinned images are not the newest build"; exit 1; }
log "$found public images are in GHCR"
(( update == 0 )) || log "$updated pins moved to the newest build"
