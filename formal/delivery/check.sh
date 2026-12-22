#!/usr/bin/env bash
# Model checks of the customer delivery protocol (#1064).
#
# Each model has an expected outcome. The safe models must pass. Each model with
# one guard removed must fail on the property that guard protects: a guard whose
# removal breaks nothing is not shown to be needed, and a pass that cannot fail
# proves nothing. A run counts only when TLC's exit code, the class of the result
# and the property name all match; an evaluation error, a crash, running out of
# memory or a timeout is a failure whatever the log says.
#
# Usage: formal/delivery/check.sh [quick|deep]
#   quick (default): every model at the bounds CI checks, a few minutes.
#   deep: larger bounds (three revisions, health that flaps, two epochs with
#   progress, a return to the first cell). It needs more memory and time than a
#   hosted runner has, so it runs by hand on a dedicated host, never in CI; the
#   pull request that changes the models records its result with the SHA.
#   Two combinations are in no profile, because TLC does not finish them on
#   the hardware available: three revisions with two epochs (over 22 million
#   distinct states without an end on 12 cores), and progress with two epochs
#   and health that flaps (its liveness check ran for hours over 7.5 million
#   states). Health that flaps is checked for safety in safety-flapping, and
#   progress across two epochs in progress-deep, without flapping.
#
# FORMAL_WORKERS sets TLC's worker count (default: one per processor); a shared
# host passes fewer. FORMAL_LOG_DIR keeps every TLC log (default: a temporary directory, removed on
# success). TLC is downloaded at a pinned version and checked against its SHA-256.
set -euo pipefail

TLA_VERSION=v1.8.0
TLA_SHA256=b6cd3c359d6b9f5ee8af6699fb8e0e87606cbbff644954fbe79fd8f4b68da6f7

# TLC exit codes (tlc2.output.EC.ExitStatus in v1.8.0).
EXIT_PASS=0
EXIT_INVARIANT=12
EXIT_PROPERTY=13

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
logs=${FORMAL_LOG_DIR:-$work/logs}
mkdir -p "$logs"
trap 'rm -rf "$work"' EXIT

profile=${1:-quick}
case "$profile" in
  quick|deep) ;;
  *) echo "usage: $0 [quick|deep]" >&2; exit 2 ;;
esac

jar="$work/tla2tools.jar"
curl --fail --silent --show-error --location --retry 3 \
  --connect-timeout 20 --max-time 300 \
  --output "$jar" \
  "https://github.com/tlaplus/tlaplus/releases/download/${TLA_VERSION}/tla2tools.jar"
echo "${TLA_SHA256}  ${jar}" | sha256sum --check --quiet

java -version 2>&1 | head -1
echo "TLC ${TLA_VERSION}, $(nproc) processors, profile ${profile}"

failures=0

# check <config> <module> <expected> <minutes>, where expected is "pass",
# "invariant:<Name>" or "property:<Name>" (an action or temporal property).
check() {
  local config=$1 module=$2 expected=$3 minutes=$4
  local log="$logs/${config}.log" status=0 started=$SECONDS
  (cd "$here" && timeout --kill-after=30 "${minutes}m" \
    java -XX:+UseParallelGC -cp "$jar" tlc2.TLC \
    -workers "${FORMAL_WORKERS:-auto}" -noGenerateSpecTE -metadir "$work/${config}.states" \
    -config "${config}.cfg" "${module}.tla") > "$log" 2>&1 || status=$?
  local took=$((SECONDS - started))

  local ok=false
  case "$expected" in
    pass)
      [ "$status" -eq "$EXIT_PASS" ] && grep -q 'No error has been found' "$log" && ok=true ;;
    invariant:*)
      [ "$status" -eq "$EXIT_INVARIANT" ] &&
        grep -qE "^Error: Invariant ${expected#invariant:} is violated" "$log" && ok=true ;;
    property:*)
      [ "$status" -eq "$EXIT_PROPERTY" ] &&
        grep -qE "^Error: (Action|Temporal) property ${expected#property:} (is|was) violated" "$log" &&
        ok=true ;;
  esac

  if [ "$ok" = true ]; then
    if [ "$expected" = pass ]; then
      echo "ok    ${config} (${took}s): $(grep -E 'distinct states found' "$log" | tail -1)"
    else
      echo "ok    ${config} (${took}s): ${expected#*:} violated, as expected" \
        "($(grep -cE '^State [0-9]+:' "$log") states in the counterexample)"
    fi
    return
  fi

  echo "FAIL  ${config} (${took}s): expected ${expected}, TLC exited ${status}" \
    "(124 or 137 is the ${minutes} minute timeout); full log: ${log}"
  tail -n 200 "$log"
  failures=$((failures + 1))
  FORMAL_KEEP_LOGS=true
}

FORMAL_KEEP_LOGS=false

# Child writes: stale leaders, foreign owners, late CREATE, PATCH and DELETE.
check child-writes ChildWrites pass 10
check child-without-stamp ChildWrites invariant:LiveChildIntact 10
check child-without-precondition ChildWrites invariant:LiveChildIntact 10
check child-without-tomb ChildWrites invariant:NoResurrection 10
check child-without-owner-check ChildWrites invariant:NoForeignTouched 10

# One outbox delivery attempt: lease, resource UID and manifest digest.
check ack-attempt AckAttempt pass 10
check ack-without-uid AckAttempt property:AckSound 10
check ack-without-digest AckAttempt property:AckSound 10
check ack-without-lease AckAttempt property:AckSound 10

# Protection and DELETE of one object on the apply journal (#1071).
check apply-protection ApplyProtection pass 10
check apply-protection-without-begin-check ApplyProtection invariant:NeverDeletedWhileProtected 10
check apply-protection-without-pending-check ApplyProtection invariant:NeverDeletedWhileProtected 10
check apply-protection-unconditional-abort ApplyProtection invariant:NeverStoredAfterAbort 10
check apply-protection-admit-without-check ApplyProtection invariant:NeverStoredAfterAbort 10

# The whole apply protocol (#1071), one part at a time: each part alone with
# every guard, then one configuration per finding of the fourth review with its
# guard removed. A CREATE the webhook admitted and that has no terminal proof
# stays pending under weak fairness: create-unprovable shows it.
for part in create issuance issuance-owner-reference protection scale canary pause port; do
  check "apply-protocol-${part}" ApplyProtocol pass 10
done
check apply-protocol-create-progress ApplyProtocol pass 10
check apply-protocol-create-unprovable ApplyProtocol property:CreateEndsWithoutException 10
check apply-protocol-read-before-evidence ApplyProtocol invariant:NoOrphanCreate 10
check apply-protocol-unconditional-abort ApplyProtocol invariant:NeverStoredAfterAbort 10
check apply-protocol-admit-without-check ApplyProtocol invariant:NeverStoredAfterAbort 10
check apply-protocol-forged-manager ApplyProtocol invariant:NoForeignSecretDeleted 10
check apply-protocol-rebound-issuance ApplyProtocol invariant:NoForeignSecretDeleted 10
check apply-protocol-late-reference ApplyProtocol invariant:NoForeignSecretDeleted 10
check apply-protocol-expect-after-create ApplyProtocol invariant:NoOrphanAfterAbsence 10
check apply-protocol-forget-before-drain ApplyProtocol invariant:NoOrphanAfterAbsence 10
check apply-protocol-serve-terminating ApplyProtocol invariant:ProtectedNeverDeleted 10
check apply-protocol-stale-retire ApplyProtocol invariant:ProtectedNeverDeleted 10
check apply-protocol-retargeted-writer ApplyProtocol invariant:NoForeignAutoscalerDeleted 10
check apply-protocol-no-reservation ApplyProtocol invariant:SingleScaleWriter 10
check apply-protocol-past-safe-step ApplyProtocol invariant:ReturnsToSafeStep 10
check apply-protocol-pause-race ApplyProtocol invariant:NeverLiftsAnotherPause 10
check apply-protocol-unkeyed-path ApplyProtocol invariant:ServedPathKept 10

# The simplified apply design on shared state (#1071): one configuration per
# structural guarantee or guard removed, each on the invariant it protects.
for mutant in other-chain:SingleScaleChain reused-root:RetirementIsMonotonic \
  shared-issuer:NoForeignMutation second-weight-writer:ExactSafeStepRecovery \
  pause-consumed:IndependentPause shared-namespace:NoForeignMutation \
  barrier-without-cas:NoResurrection decision-without-cas:NoStaleMutation \
  drain-desired-only:StablePathAvailable 5xx-as-proof:NoResurrection \
  compensate-on-unknown:ActivationMatchesDesired \
  certify-before-drain:ScaleTransitionSafe retire-protected:NoLiveChildDeleted \
  retire-protected-compensation:CompensationRestoresContent \
  drain-without-pending:NoFalseDeletion; do
  check "apply-design-${mutant%%:*}" ApplyDesign "invariant:${mutant#*:}" 20
done

# Each interleaving of section 11.3 is reachable: the witness property is
# violated, and its counterexample is the trace.
for witness in 1 2 3 4 5 6 7 8 9 10; do
  check "apply-design-witness-${witness}" ApplyDesign "property:NeverW${witness}" 20
done

# The delivery protocol, one mutant per guard.
check without-revision-check DeliveryProtocol invariant:NoRegressiveWrite 20
check without-tomb DeliveryProtocol invariant:NoLeftoverAfterDelete 20
check without-observed-generation DeliveryProtocol invariant:NoFalseActivation 20
check without-status-sequence DeliveryProtocol property:ActivationOnLatestHealth 20
check without-current-revision DeliveryProtocol property:ActivationOfDesired 20
check without-serving-guard DeliveryProtocol invariant:ServingObjectsIntact 20
check without-compensation DeliveryProtocol invariant:ServedNeverCancelled 20
check without-ack-read-back DeliveryProtocol invariant:AckTruthful 20
check without-prepare-first DeliveryProtocol invariant:TrafficTargetIntact 20
check without-route-confirmation DeliveryProtocol invariant:TrafficTargetIntact 20

if [ "$profile" = quick ]; then
  check safety DeliveryProtocol pass 30
  check safety-cell-lost DeliveryProtocol pass 30
  check progress DeliveryProgress pass 30
  check progress-broken DeliveryProgress pass 30
  check progress-cell-down DeliveryProgress property:DeletionCompletes 30
  check apply-design-safety-quick ApplyDesign pass 20
  check apply-design-progress-quick ApplyDesign pass 20
  check apply-design-progress-promotion-quick ApplyDesign pass 20
  check apply-design-pending-without-evidence-quick ApplyDesign pass 20
  check apply-design-progress-without-evidence-quick ApplyDesign property:DeletionCompletes 20
else
  check safety-flapping DeliveryProtocol pass 120
  check safety-deep DeliveryProtocol pass 240
  check progress-deep DeliveryProgress pass 240
  check progress-return DeliveryProgress pass 120
  check apply-protocol-protection-deep ApplyProtocol pass 60
  check apply-protocol-pause-deep ApplyProtocol pass 60
  check apply-design-safety ApplyDesign pass 60
  check apply-design-safety-no-evidence ApplyDesign pass 60
  check apply-design-safety-double-loss ApplyDesign pass 30
  check apply-design-safety-three-revisions ApplyDesign pass 60
  check apply-design-progress ApplyDesign pass 240
  check apply-design-progress-promotion ApplyDesign pass 240
  check apply-design-pending-without-evidence ApplyDesign pass 240
  check apply-design-progress-without-evidence ApplyDesign property:DeletionCompletes 60
fi

if [ "$FORMAL_KEEP_LOGS" = true ] && [ -z "${FORMAL_LOG_DIR:-}" ]; then
  kept=$(mktemp -d)
  cp -r "$logs" "$kept/"
  echo "logs kept in ${kept}/logs"
fi

exit "$failures"
