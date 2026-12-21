#!/usr/bin/env bash
# Model checks of the customer delivery protocol (#1064).
#
# Each model has an expected outcome. The safe models must pass. Each model with
# one guard removed must fail on the property that guard protects: a guard whose
# removal breaks nothing is not shown to be needed, and a pass that cannot fail
# proves nothing.
#
# Usage: formal/delivery/check.sh [--full]
#   Without arguments: every safety model, every mutant and the quick progress
#   profile, in a few minutes. --full also runs progress.cfg, about 30 minutes on
#   twelve cores.
#
# TLC is downloaded at a pinned version and checked against its SHA-256.
set -euo pipefail

TLA_VERSION=v1.8.0
TLA_SHA256=b6cd3c359d6b9f5ee8af6699fb8e0e87606cbbff644954fbe79fd8f4b68da6f7

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

full=false
case "${1:-}" in
  --full) full=true ;;
  "") ;;
  *) echo "usage: $0 [--full]" >&2; exit 2 ;;
esac

jar="$work/tla2tools.jar"
curl --fail --silent --show-error --location --retry 3 \
  --output "$jar" \
  "https://github.com/tlaplus/tlaplus/releases/download/${TLA_VERSION}/tla2tools.jar"
echo "${TLA_SHA256}  ${jar}" | sha256sum --check --quiet

failures=0

# check <config> <module> <expected>, where expected is "pass" or the name of
# the property that must be violated.
check() {
  local config=$1 module=$2 expected=$3
  local log="$work/${config}.log" status=0
  (cd "$here" && java -XX:+UseParallelGC -cp "$jar" tlc2.TLC \
    -workers auto -noGenerateSpecTE -metadir "$work/${config}.states" \
    -config "${config}.cfg" "${module}.tla") > "$log" 2>&1 || status=$?

  if [ "$expected" = pass ]; then
    if [ "$status" -eq 0 ] && grep -q 'No error has been found' "$log"; then
      echo "ok    ${config}: $(grep -E 'distinct states found' "$log" | tail -1)"
      return
    fi
  elif grep -qE "(Invariant|Temporal property|Action property) ${expected} (is|was) violated" "$log"; then
    echo "ok    ${config}: ${expected} violated, as expected"
    return
  fi

  echo "FAIL  ${config}: expected ${expected}, TLC exited ${status}"
  sed -n '1,200p' "$log"
  failures=$((failures + 1))
}

check safety DeliveryProtocol pass
check without-revision-check DeliveryProtocol NoRegressiveWrite
check without-tomb DeliveryProtocol NoLeftoverAfterDelete
check without-child-tomb DeliveryProtocol NoLeftoverAfterDelete
check without-observed-generation DeliveryProtocol NoFalseActivation
check without-status-sequence DeliveryProtocol ActivationOnLatestHealth
check without-current-revision DeliveryProtocol CancelledNeverActive
check without-stamp DeliveryProtocol NoLiveChildDeleted
check without-child-precondition DeliveryProtocol NoLiveChildDeleted
check without-prepare-first DeliveryProtocol ServingCellIntact
check progress-quick DeliveryProgress pass
check progress-cell-down DeliveryProgress DeletionCompletes
if [ "$full" = true ]; then
  check progress DeliveryProgress pass
fi

exit "$failures"
