#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# emulator-pins.sh
#
# Checks that EMULATOR_SHA256 and PROVISIONER_SHA256 in taskfiles/staging.yml are the sums the
# pinned release (EMULATOR_REPOSITORY at EMULATOR_VERSION) publishes in its .sha256 assets. A
# version bump that kept the old sums passed CI and stopped the staging rebuild at the checksum,
# after staging:down (#1864). ci.yml runs it on a pull request that changes the taskfile.
#
# A missing or unreachable asset is a failure: the host could not install that release either.
# Needs curl. Reads the release as anyone can, with no token.
#
# Environment, for tests: STAGING_TASKFILE (the taskfile to read), EMULATOR_RELEASE_BASE_URL
# (default https://github.com), EMULATOR_PINS_TIMEOUT (seconds per asset, default 30).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
taskfile="${STAGING_TASKFILE:-taskfiles/staging.yml}"
base_url="${EMULATOR_RELEASE_BASE_URL:-https://github.com}"
timeout="${EMULATOR_PINS_TIMEOUT:-30}"

log() { printf 'emulator-pins: %s\n' "$*" >&2; }

# The value of a top-level var of the taskfile, a literal on one line, declared exactly once.
pin() {
  local name=$1 lines
  lines=$(grep -E "^  ${name}: " "$taskfile" || true)
  if [[ -z $lines || $lines == *$'\n'* ]]; then
    log "$taskfile must declare $name exactly once, as '  $name: <value>'"
    exit 1
  fi
  local value=${lines#"  ${name}: "}
  value=${value%%[[:space:]]#*}
  value=${value%"${value##*[![:space:]]}"}
  if [[ -z $value || $value == *'{{'* || $value == *[\"\']* ]]; then
    log "$taskfile: $name must be a plain literal, got '$value'"
    exit 1
  fi
  printf '%s' "$value"
}

repository=$(pin EMULATOR_REPOSITORY)
version=$(pin EMULATOR_VERSION)

fail=0
for entry in EMULATOR_SHA256=aws-emulator-fork-linux-x64 PROVISIONER_SHA256=eks-provisioner-linux-x64; do
  name=${entry%%=*} asset=${entry#*=}
  pinned=$(pin "$name")
  url="$base_url/$repository/releases/download/$version/$asset.sha256"
  status=0
  body=$(curl -fsSL --connect-timeout 10 --max-time "$timeout" --retry 2 "$url" 2>&1) || status=$?
  if ((status != 0)); then
    log "cannot read $asset.sha256 of $repository $version (curl exit $status, ${timeout}s limit): $url: $body"
    fail=1
    continue
  fi
  published=${body%%[[:space:]]*}
  if [[ ! $published =~ ^[0-9a-f]{64}$ ]]; then
    log "$url does not start with a SHA-256: '${body:0:100}'"
    fail=1
  elif [[ $published != "$pinned" ]]; then
    log "$name is $pinned, but $repository $version publishes $published for $asset ($url)"
    fail=1
  else
    log "$name matches $asset.sha256 of $repository $version"
  fi
done
exit "$fail"
