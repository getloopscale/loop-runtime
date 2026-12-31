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
# Usage: formal/delivery/check.sh [quick|deep|extended] [check]
#   check: run only the check of that name in the profile, with the same bounds,
#   timeout and expected outcome; a name that selects no check fails the run.
#   quick (default): every model at the bounds CI checks, a few minutes.
#   deep: larger bounds (three revisions, health that flaps, two epochs with
#   progress, a return to the first cell, a status binding with three records
#   and two resources, two failed requests in a handoff). It needs more memory and time than a
#   hosted runner has, so it runs by hand on a dedicated host, never in CI; the
#   pull request that changes the models records its result with the SHA.
#   Two combinations are in no profile, because TLC does not finish them on
#   the hardware available: three revisions with two epochs (over 22 million
#   distinct states without an end on 12 cores), and progress with two epochs
#   and health that flaps (its liveness check ran for hours over 7.5 million
#   states). Health that flaps is checked for safety in safety-flapping, and
#   progress across two epochs in progress-deep, without flapping.
#   extended: only the checks too large for deep, run by hand on a runner with a
#   disk of their own, never in CI. cell-deadlines-two-cells-deep has 2.19 billion
#   distinct states (the product of the one-cell check's states with the same
#   clock, halved by symmetry; the same count predicts the two-cell quick check
#   exactly), 10.5 to 16 hours with 4 workers and 155 to 255 GB of disk without
#   checkpoints, measured on 2026-12-25. cell-deadlines-liveness-deep (two cells, no
#   symmetry, a liveness property) has about 79 million states by the same count; on
#   2026-12-25 it reached 10.6 million in 51 minutes on 3 workers, slowing from 0.41 to
#   0.22 million a minute while its liveness checks grew with the graph, with 3.9 GB of disk.
#   Both timeouts come from those measurements.
#
# FORMAL_GROUP runs only the checks of one group of models (group_of below), so
# CI runs the groups as parallel jobs. FORMAL_LIST_GROUPS=true runs nothing and
# prints the group of every check the profile has, one per line, for CI to
# compare with its jobs; FORMAL_LIST_CHECKS=true prints "<group> <check> <module>" instead
# (.github/scripts/formal_group_inputs.py keys each group on them).
# A model without a group fails the run, and so does a group that selects no check.
#
# FORMAL_WORKERS sets TLC's worker count (default: one per processor); a shared
# host passes fewer. FORMAL_LOG_DIR keeps every TLC log (default: a temporary directory, removed on
# success). TLC is the jar in formal/tools, checked against its SHA-256 (see formal/tools/NOTICE).
# TLC runs without checkpoints: a run is never resumed, and a checkpoint copies the queue, which
# doubles the disk a large check needs. Its state files go under TMPDIR, so a host gives a run a
# disk of its own by pointing TMPDIR there.
set -euo pipefail

# TLC is formal/tools/tla2tools.jar, a build of tlaplus master at 7c00e6c that the
# tlaplus v1.8.0 release served until 2026-12-24. That release replaces its assets,
# so the jar lives here; formal/tools/NOTICE has its origin and license, and how to
# move to another TLC.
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
  quick|deep|extended) ;;
  *) echo "usage: $0 [quick|deep|extended] [check]" >&2; exit 2 ;;
esac
selected_check=${2:-}
matched=0

group=${FORMAL_GROUP:-}
listing=${FORMAL_LIST_GROUPS:-false}
list_checks=${FORMAL_LIST_CHECKS:-false}
[ "$list_checks" != true ] || listing=true

# group_of <module> <config> prints the CI job that checks the configuration.
# The configurations of ApplyDesign that take most of a job's time each have
# a job of their own.
group_of() {
  case "$1" in
    ChildWrites|DependentDelete|AckAttempt|FinalizerRelease|RouteHysteresis|FirstRoute|PreviewRoute|PendingConfiguration|CandidateOutcome) echo delivery ;;
    # The slowest checks of the delivery models each lead a group of their own, so no job
    # carries two of them (measured times in formal.yml).
    DeliveryProtocol)
      case "$2" in
        safety-cell-lost) echo delivery-cell-lost ;;
        *) echo delivery ;;
      esac ;;
    DeliveryProgress)
      case "$2" in
        progress) echo delivery-progress ;;
        *) echo delivery-progress-faults ;;
      esac ;;
    AbsenceProof)
      case "$2" in
        absence-recreate-*|absence-proof-unstable) echo absence-recreate ;;
        *) echo absence-proof ;;
      esac ;;
    # The checks of StatusVersion that take minutes each have a job of their own, so the
    # longest job is one check and not their sum: on run 52126706435 the group of the
    # certification took 430s, 136s, 243s, 68s and 92s in a row, and status-version 485s
    # and 569s.
    StatusVersion)
      case "$2" in
        status-version-certification-liveness-drops) echo status-version-certification-drops ;;
        status-version-certification-liveness|status-version-without-reactivation*) echo status-version-certification-liveness ;;
        status-version-certification*) echo status-version-certification ;;
        status-version-liveness) echo status-version-liveness ;;
        *) echo status-version ;;
      esac ;;
    ApplyProtection|ApplyProtocol|FieldOwnership) echo apply-protocol ;;
    ActivationDecision) echo activation-decision ;;
    CellDeadlines) echo cell-deadlines ;;
    AlternationReach) echo apply-design ;;
    RestoreRecovery|RestorePerEnvironment|RestoreCellFence|OperatorUpgrade) echo evolution ;;
    # The rest of ApplyDesign, apart from the progress checks and mutants that
    # apply-design-progress and apply-design-mutants take, goes in three groups balanced by the time each check took on
    # pull request run 52427859257, led by its three slowest: handoff-safety (200s), with the
    # other checks of the handoff, 317s in all; scale-alternate-safety (114s), with the other
    # scale and alternation checks, the longest witness and barrier-safety, 329s;
    # recovery-safety (59s), with everything else, 363s. As one group they took 1009s, and the merge group ran past its
    # 22 minute step (#1246). The second of those took 566s of TLC on run 52529082515 and is three
    # groups now, by the times of that run: scale-alternate-safety alone (195s); the traffic
    # alternation, the objects and barrier-safety (193s); the longest witness and the convergence
    # (178s). The checks of the objects a candidate defers while an owner holds them (#1739)
    # took 409s of the 703s their group with the progress checks and mutants ran on pull request run 52753490577
    # before its 12 minute step stopped it, and are two groups led by the two slowest:
    # held-deadline (183s) with the status that reports the hold, 240s; held-converge (141s)
    # with its mutant, 169s. On pull request run 52764444163 apply-design took 584s of its 588s
    # step budget, recovery-safety 396s of them, and apply-design-handoff 545s, handoff-safety
    # 269s: recovery-safety and each check of the handoff have a group of their own now, and so
    # do the three checks of apply-design-alternate-traffic (barrier-safety 93s,
    # scale-alternate-traffic-safety 78s, scale-objects-safety 52s), 223s of its 294s budget. The progress checks and the mutants that are left are a group
    # each: with the checks of #1715 and #1719 the progress checks took 464s and the mutants
    # 369s on 2 CPUs of the test runner host (commit 563f1098a).
    ApplyDesign)
      case "$2" in
        apply-design-scale-safety) echo apply-design-scale ;;
        apply-design-scale-pause-two-safety) echo apply-design-scale-pause-two ;;
        apply-design-handoff-safety) echo apply-design-handoff ;;
        apply-design-progress-handoff) echo apply-design-handoff-progress ;;
        apply-design-progress-handoff-without-recovery) echo apply-design-handoff-progress-without-recovery ;;
        apply-design-recovery-safety) echo apply-design-recovery ;;
        apply-design-scale-alternate-safety) echo apply-design-alternate ;;
        apply-design-barrier-safety) echo apply-design-alternate-traffic ;;
        apply-design-scale-alternate-traffic-safety) echo apply-design-scale-alternate-traffic ;;
        apply-design-scale-objects-safety) echo apply-design-scale-objects ;;
        apply-design-progress-converge|apply-design-witness-10) echo apply-design-converge ;;
        apply-design-progress-held-deadline|apply-design-progress-held-reported|apply-design-progress-held-unreported) echo apply-design-held-deadline ;;
        apply-design-progress-held-converge|apply-design-progress-held-converge-never-released) echo apply-design-held-converge ;;
        apply-design-progress-*) echo apply-design-progress ;;
        apply-design-mutant-*) echo apply-design-mutants ;;
        *) echo apply-design ;;
      esac ;;
    *) echo "" ;;
  esac
}

jar="$here/../tools/tla2tools.jar"
if [ "$listing" != true ]; then
echo "${TLA_SHA256}  ${jar}" | sha256sum --check --quiet

java -version 2>&1 | head -1
echo "TLC ${TLA_VERSION}, $(nproc) processors, ${FORMAL_WORKERS:-auto} workers, profile ${profile}," \
  "group ${group:-all}, commit $(git -C "$here" rev-parse --short HEAD 2>/dev/null || echo unknown)"
fi

failures=0
ran=0

# check <config> <module> <expected> <minutes> [extended], where expected is "pass",
# "invariant:<Name>" or "property:<Name>" (an action or temporal property). A check
# marked extended runs in the extended profile only, and that profile runs nothing else.
check() {
  local config=$1 module=$2 expected=$3 minutes=$4 only=${5:-}
  local in
  if [ -n "$selected_check" ]; then
    [ "$config" = "$selected_check" ] || return 0
  fi
  if [ "$profile" = extended ]; then
    [ "$only" = extended ] || return 0
  elif [ "$only" = extended ]; then
    return 0
  fi
  [ -z "$selected_check" ] || matched=$((matched + 1))
  in=$(group_of "$module" "$config")
  if [ -z "$in" ]; then
    echo "FAIL  ${config}: module ${module} has no group in group_of, so no CI job checks it"
    failures=$((failures + 1))
    return
  fi
  if [ "$list_checks" = true ]; then
    echo "$in $config $module"
    return
  elif [ "$listing" = true ]; then
    echo "$in"
    return
  fi
  if [ -n "$group" ] && [ "$in" != "$group" ]; then
    return
  fi
  ran=$((ran + 1))
  local log="$logs/${config}.log" status=0 started=$SECONDS
  # A check that must pass checks its temporal properties once, on the complete state graph
  # (-lncheck final): the same check as TLC's default, which also stops every worker each time
  # the graph doubles to check what it has so far. Those stops took 214 s of the 762 s of
  # status-version-liveness on run 52560377895. A check that must find a violation keeps the
  # default, where they find it before the graph is complete.
  local lncheck=()
  [ "$expected" = pass ] && lncheck=(-lncheck final)
  (cd "$here" && timeout --kill-after=30 "${minutes}m" \
    java -XX:+UseParallelGC -cp "$jar" tlc2.TLC "${lncheck[@]}" \
    -workers "${FORMAL_WORKERS:-auto}" -noGenerateSpecTE -checkpoint 0 -metadir "$work/${config}.states" \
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

# The fenced DELETE of a root's dependent (#1710): the condemnation on record, the passes and the
# restore on a root a candidate shares with the confirmed revision.
check dependent-delete DependentDelete pass 10
check dependent-delete-prune-first DependentDelete pass 10
check dependent-delete-finish-first-alone DependentDelete pass 10
check dependent-delete-without-record DependentDelete invariant:NoLiveChildDeleted 10
check dependent-delete-without-generation DependentDelete invariant:NoLiveChildDeleted 10
check dependent-delete-without-precondition DependentDelete invariant:NoForeignMutation 10
check dependent-delete-without-owner-check DependentDelete invariant:NoForeignMutation 10
check dependent-delete-apply-keeps-condemned DependentDelete invariant:NoLiveChildDeleted 10
check dependent-delete-apply-refuses-alone DependentDelete pass 10
check dependent-delete-without-foreground DependentDelete invariant:CertifiedHasCapacity 10
check dependent-delete-certify-on-prune DependentDelete invariant:CertifiedHasCapacity 10
check dependent-delete-without-hold-router-objects DependentDelete invariant:HostServed 10
check dependent-delete-abandon-before-prune DependentDelete invariant:RestoreLeavesNoCandidateObject 10
check dependent-delete-without-release-after-rollback DependentDelete invariant:NoLiveChildDeleted 10
check dependent-delete-stale-finish DependentDelete invariant:NoLiveChildDeleted 10
check dependent-delete-without-wait-under-way DependentDelete invariant:NoLiveChildDeleted 10
check dependent-delete-witness-restore DependentDelete invariant:RestoreNeverEnds 10
check dependent-delete-witness-certified DependentDelete invariant:NeverCertified 10

# The candidate's outcome: the one slot of the release between the agent and the operator.
check candidate-outcome CandidateOutcome pass 10
check candidate-outcome-without-record-first CandidateOutcome property:Resolves 10
check candidate-outcome-without-admitted-only CandidateOutcome property:Resolves 10
check candidate-outcome-without-settle-first CandidateOutcome property:Resolves 10

# One outbox delivery attempt: lease, resource UID and manifest digest.
check ack-attempt AckAttempt pass 10
check ack-without-uid AckAttempt property:AckSound 10
check ack-without-digest AckAttempt property:AckSound 10
check ack-without-lease AckAttempt property:AckSound 10

# The operator's removal of a finalizer that names no attempt (#1528).
check finalizer-release FinalizerRelease pass 10
check finalizer-release-by-generation FinalizerRelease invariant:RootKept 10
check finalizer-release-without-uid FinalizerRelease invariant:HoldReleasedOnRecord 10
check finalizer-release-cleanup-by-label FinalizerRelease invariant:CleanupHoldMarkedOnRecord 10

# Status version: the outbox orders statuses by a version it keeps, and certifies ACTIVE.
check status-version StatusVersion pass 15
check status-version-liveness StatusVersion pass 15
check status-version-without-version StatusVersion property:NeverOlder 10
check status-version-without-revision StatusVersion invariant:AcceptedOfAckedKey 10
check status-version-without-epoch StatusVersion invariant:AcceptedOfAckedKey 10
check status-version-without-read-after StatusVersion property:NeverOlder 10
check status-version-without-resend StatusVersion property:LatestHeard 10
# The certification at two creations and two applies took 648s of TLC on run 52529082515
# (57,695,197 distinct states) and runs in the deep profile; quick lowers one bound at a time.
check status-version-certification-one-uid StatusVersion pass 10
check status-version-certification-one-apply StatusVersion pass 10
check status-version-certification-liveness StatusVersion pass 15
check status-version-certification-liveness-drops StatusVersion pass 15
check status-version-without-activation-uid StatusVersion invariant:ActivatedOnAckedUID 10
check status-version-without-observed-generation StatusVersion invariant:ActivatedOnCurrentRevision 10
check status-version-without-fresh-certification StatusVersion invariant:ActivatedOnFreshObservation 10
check status-version-without-reactivation StatusVersion property:ActivatedEventually 15
check status-version-without-reactivation-once StatusVersion pass 15

# Configuration requested while an operation runs: folded into a pending deploy, never
# dropping it (#1628).
check pending-configuration PendingConfiguration pass 5
check pending-configuration-wide PendingConfiguration pass 30 extended
check pending-configuration-liveness PendingConfiguration pass 5
check pending-configuration-deep PendingConfiguration pass 30 extended
check pending-configuration-supersedes-deploy PendingConfiguration invariant:NoDeployLost 5
check pending-configuration-renders-at-request PendingConfiguration invariant:ServesOnlyDeployedReleases 5
check pending-configuration-without-reconcile PendingConfiguration invariant:ServesTheNewest 5
check pending-configuration-supersedes-configuration PendingConfiguration invariant:ServesTheNewest 5
check pending-configuration-render-skips-configuration PendingConfiguration property:StartingEnds 5
check pending-configuration-render-carries-waiting PendingConfiguration invariant:RenderedOnlyItsSet 5
check pending-configuration-cross-kind-supersede PendingConfiguration invariant:IndependentKindsSurvive 5
check pending-configuration-deadline-supersedes-pending PendingConfiguration invariant:NoDeployLost 5
check pending-configuration-delete PendingConfiguration pass 5
check pending-configuration-delete-in-flight-first PendingConfiguration invariant:NothingOpenAfterDelete 5
check pending-configuration-delete-open-after PendingConfiguration invariant:NothingOpenAfterDelete 5

# The one decision that activates or cancels a delivery operation (#1094, part (d)).
check activation-decision ActivationDecision pass 5
check activation-decision-liveness ActivationDecision pass 5
check activation-decision-without-validity ActivationDecision invariant:ActivatedOnValidRequest 5
check activation-decision-without-session ActivationDecision invariant:ActivatedOnValidRequest 5
check activation-decision-without-intent ActivationDecision invariant:ActivatedOnValidRequest 5
check activation-decision-without-fresh ActivationDecision invariant:ActivatedOnFreshStatus 5
check activation-decision-without-components ActivationDecision invariant:ActivatedWithEveryComponentReady 5
check activation-decision-without-in-flight ActivationDecision invariant:OneTerminal 5
check activation-decision-without-atomic-terminal ActivationDecision invariant:OneTerminal 5
check activation-decision-without-asking-again ActivationDecision property:Settles 5
check activation-decision-without-observed-deadline ActivationDecision invariant:FailedOnObservedDeadline 5
check activation-decision-without-fail-lock ActivationDecision invariant:OneTerminal 5
check activation-decision-without-ready-guard ActivationDecision invariant:FailedOnlyWhileNotReady 5
check activation-decision-empty-deploy ActivationDecision pass 5
check activation-decision-empty-any-kind ActivationDecision invariant:EmptyActivatedOnlyForRemoval 5
check activation-decision-pointer-apart ActivationDecision invariant:PointerFollowsTheTerminal 5

# The deadlines of operations under the cells' observation (#1094, part (d)). What each
# configuration checks, and why safety is checked on one cell and on two, is in the
# model's header.
check cell-deadlines CellDeadlines pass 10
check cell-deadlines-two-cells CellDeadlines pass 20
check cell-deadlines-liveness CellDeadlines pass 10
check cell-deadlines-without-carried CellDeadlines invariant:CountedOnlyCarryingReports 5
check cell-deadlines-without-seq CellDeadlines invariant:CountedOnlyCarryingReports 5
check cell-deadlines-without-session CellDeadlines invariant:NoConsumptionWhileUnknown 5
check cell-deadlines-without-new-reference CellDeadlines invariant:ConsumedOnlyObservedTime 5
check cell-deadlines-without-observed CellDeadlines invariant:NoDecisionWhileUnknown 5
check cell-deadlines-without-env-observed CellDeadlines invariant:NoDecisionWhileUnknown 5
check cell-deadlines-without-per-cell CellDeadlines property:Independent 5
check cell-deadlines-operations CellDeadlines pass 10
check cell-deadlines-without-op CellDeadlines invariant:ConsumedOnlyObservedTime 5
check cell-deadlines-without-op-decidable CellDeadlines invariant:NoDecisionWhileUnknown 5
check cell-deadlines-without-unavailable-reset CellDeadlines invariant:NoDecisionWhileUnknown 5
check cell-deadlines-without-unavailable-reset-credit CellDeadlines invariant:NoCreditAcrossUnavailable 5
check cell-deadlines-delivery CellDeadlines pass 10
check cell-deadlines-delivery-reaches CellDeadlines invariant:NoDeliveryFailure 5
check cell-deadlines-without-delivery-seq CellDeadlines invariant:DeliveryCountedOnce 5
check cell-deadlines-without-delivery-session CellDeadlines invariant:DeliveryCountsOnlyCurrentReports 5
check cell-deadlines-without-delivery-new-reference CellDeadlines invariant:DeliveryConsumedOnlyObservedTime 5
check cell-deadlines-without-delivery-observed CellDeadlines invariant:NoDecisionWhileUnknown 5
check cell-deadlines-delivery-operations CellDeadlines pass 10
check cell-deadlines-without-delivery-issue CellDeadlines invariant:DeliveryCountsOnlyCurrentReports 5
check cell-deadlines-without-delivery-unacked CellDeadlines invariant:NoDeliveryFailureAfterAck 5
check cell-deadlines-delivery-liveness CellDeadlines pass 10
check cell-deadlines-without-delivery-per-cell CellDeadlines property:DeliveryIndependent 5
check cell-deadlines-without-delivery-ack-open CellDeadlines invariant:NoAckAfterDeliveryFailure 5
check cell-deadlines-without-delivery-spent CellDeadlines invariant:NoDeliveryFailureBeforeBudget 5
check cell-deadlines-without-delivery-current-op CellDeadlines invariant:DeliveryFailureEnabled 5
check cell-deadlines-without-delivery-accumulation CellDeadlines invariant:DeliveryConsumedExactly 5
check cell-deadlines-without-delivery-count-open CellDeadlines invariant:NoDeliveryCountAfterEnd 5
check cell-deadlines-without-delivery-count-unacked CellDeadlines invariant:NoDeliveryCountAfterEnd 5

# Field ownership of one applied object: the attempt's manager while it writes,
# the stable manager at rest, and recovery after a restart (#1247).
check field-ownership FieldOwnership pass 10
check field-ownership-without-rename-back FieldOwnership invariant:NoOrphanEntry 10
check field-ownership-without-recovery FieldOwnership invariant:NoOrphanEntry 10
check field-ownership-unconditional FieldOwnership invariant:OtherKept 10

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

# The simplified apply design on shared state (#1071). apply_design_configs.py
# writes one configuration per scenario, mutant, witness and progress profile
# and lists each with its expected result in apply-design-checks.txt: a
# mutant must violate the property its guard protects, a witness must reach
# the end of its interleaving. Deep lines run in the deep profile only.
while read -r scope config expected; do
  if [ "$scope" = quick ]; then
    # The configurations with a job of their own (group_of) take most of it:
    # 292s and 339s on ubuntu-latest (run 51251074762).
    case "$(group_of ApplyDesign "$config")" in
      apply-design|apply-design-handoff|apply-design-alternate|apply-design-recovery) minutes=20 ;;
      *) minutes=10 ;;
    esac
    check "$config" ApplyDesign "$expected" "$minutes"
  elif [ "$profile" = deep ]; then
    check "$config" ApplyDesign "$expected" 240
  fi
done < "$here/apply-design-checks.txt"

# Witness that scale-alternate-safety is not vacuous: under HTTP at zero the route
# goes to zero behind the interceptor and back to the Service (#1071).
check alternation-reach AlternationReach invariant:AlternationUnreached 10
# Negative control: without the HTTP wake of KEDA there is no round trip, so the
# witness above stands on the request the interceptor held.
check alternation-without-http-wake AlternationReach pass 10

# Proof of absence: the listing binding holds the namespace until the drain (#1180). The
# drain and the hold keep orphans out; the listing is what shows nothing fenced was left
# when the release went on record.
check absence-proof AbsenceProof pass 10
check absence-without-list AbsenceProof invariant:NothingFencedAtRelease 10
check absence-without-hold AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-without-drain AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-unfenced-unowned AbsenceProof invariant:NoObjectAfterAbsent 10
# A hold stored after its namespace is gone (#1202): the operator creates the namespace again,
# labeled for cleanup only, and the namespace controller collects what was left under its name.
check absence-late-hold AbsenceProof pass 10
check absence-late-refused-by-the-read AbsenceProof invariant:LateNeverRefused 10
check absence-late-reads-the-cache AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-system-cached AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-system-unfenced AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-cleanup-cached AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-cleanup-two-selectors AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-late-hold-no-recreate AbsenceProof property:Ends 10
check absence-recreate-env-label AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-recreate-env-label-fenced AbsenceProof pass 10
check absence-recreate-env-label-unlabeled-view AbsenceProof invariant:NoObjectAfterAbsent 10
check absence-recreate-open-record AbsenceProof pass 10
# Each CREATE of the namespace again goes on record as a pending attempt, so the environment
# is not marked deleted while one is in flight (#1236).
check absence-recreate-off-record AbsenceProof invariant:NoNamespaceAfterAbsent 10
check absence-proof-unstable AbsenceProof invariant:NoNamespaceAfterAbsent 10

# HTTP at zero: the operator's hysteresis, not ApplyDesign's ScaleBudget, is what
# stops the route and the minimum from flapping once the load settles (#1071).
check route-hysteresis RouteHysteresis pass 5
check route-without-quiet-interceptor RouteHysteresis property:RouteSettles 5
check route-without-quiet-doze RouteHysteresis property:RouteSettles 5
check route-without-load-wake RouteHysteresis property:RouteSettles 5
check route-without-load-service RouteHysteresis property:RouteSettles 5
# Negative control of Reachable: the route goes back to the Service on a written
# minimum, before a replica is ready.
check route-without-replica-service RouteHysteresis invariant:Reachable 5

# The stable route of a component with no confirmed instance leads to the candidate before
# the core activates it, so the route proof of B27 can be made; only its ready pods take
# that traffic (#1715).
check first-route FirstRoute pass 5
check first-route-without-ready-endpoints FirstRoute invariant:TrafficReachesOnlyReadyPods 5
check first-route-without-route-first FirstRoute property:FirstDeployActivates 5
# A candidate the API ended with nothing confirmed has its route, then its instance, retired
# (#1952).
check first-route-without-retire-refused FirstRoute property:RefusedRevisionIsRetired 5
check first-route-without-route-first-out FirstRoute invariant:NoRouteToAGoneInstance 5
# A candidate server whose instance is not the serving one is proven through its preview twin
# on the routers' private entry point, and activated only from that proof (#1967).
check preview-route PreviewRoute pass 5
check preview-route-abandon PreviewRoute pass 5
check preview-route-admission-only PreviewRoute pass 5
check preview-route-without-twin PreviewRoute property:SecondDeployActivates 5
check preview-route-without-header PreviewRoute property:SecondDeployActivates 5
check preview-route-without-proof-all PreviewRoute invariant:ActivatedServedThroughItsTwin 5
check preview-route-without-binding PreviewRoute invariant:ActivatedServedThroughItsTwin 5
check preview-route-without-final PreviewRoute invariant:NoAbandonedActivation 5
check preview-route-without-admission PreviewRoute invariant:PreviewIsPrivate 5
check preview-route-without-converged PreviewRoute invariant:NoTrafficCut 5

# Postgres restore, old API processes and cell rebuild (phase 8 of #1062). The
# witnesses must be violated: each shows the safe model reaches its case. The
# evolution job gives the step 8 minutes, so each check here has 2 or 3.
check restore-recovery RestoreRecovery pass 3
check restore-progress RestoreRecovery pass 3
check restore-progress-cell-down RestoreRecovery property:RecoveryEnds 2
check restore-witness-deletion-and-run RestoreRecovery invariant:RestoreBeforeDeletionAndRunUnreached 2
check restore-witness-gap RestoreRecovery invariant:RecoveryRequiredAfterGapUnreached 2
check rebuild-witness-after-deletion RestoreRecovery invariant:RebuildAfterDeletionUnreached 2
check restore-without-fence RestoreRecovery invariant:RecoveredKnowsCell 2
check restore-without-gap-check RestoreRecovery invariant:ConfirmedIntentsPreserved 2
check restore-without-cancel-confirmation RestoreRecovery invariant:CancelledNeverFinished 2
check restore-per-environment RestorePerEnvironment pass 3
check restore-per-environment-witness RestorePerEnvironment invariant:MixedVerdictUnreached 2
check restore-per-environment-without-fence RestorePerEnvironment invariant:CompleteCellNotAhead 2
check restore-per-environment-without-evidence RestorePerEnvironment invariant:CompleteCellNotAhead 2
check restore-per-environment-without-restored RestorePerEnvironment invariant:CompleteCellNotAhead 2
check restore-per-environment-global RestorePerEnvironment invariant:NothingConfirmedPastIsComplete 2
# The fence per object of a restore (RestoreCellFence), one environment at one revision and
# one held command; 2 to 22 seconds each on 2 workers of the test runner host.
check restore-cell-fence RestoreCellFence pass 2
check restore-cell-fence-session-only-redundant RestoreCellFence pass 2
check restore-cell-fence-version-redundant RestoreCellFence pass 2
check restore-cell-fence-without-fence-only RestoreCellFence pass 2
check restore-cell-fence-witness RestoreCellFence invariant:MixedVerdictUnreached 2
check restore-cell-fence-witness-crash RestoreCellFence invariant:AcceptedAfterPartialCrashUnreached 2
check restore-cell-fence-witness-absent RestoreCellFence invariant:AbsentNeverComplete 2
check restore-cell-fence-witness-tombstone RestoreCellFence invariant:NewTombstoneUnreached 2
check restore-cell-fence-witness-orphan RestoreCellFence invariant:OrphanUnreached 2
check restore-cell-fence-without-release-admission RestoreCellFence invariant:CompleteCellNotAhead 2
check restore-cell-fence-without-registration-admission RestoreCellFence invariant:CompleteCellNotAhead 2
check restore-cell-fence-strict RestoreCellFence invariant:NewGenerationAdmitted 2
check restore-cell-fence-from-cache RestoreCellFence invariant:CompleteCellNotAhead 2
check restore-cell-fence-serves-fence-only RestoreCellFence invariant:FenceOnlyNeverServed 2
check restore-cell-fence-without-generations RestoreCellFence invariant:CompleteCellNotAhead 2
check restore-cell-fence-absent-as-fenced RestoreCellFence invariant:CompleteCellNotAhead 2
check restore-cell-fence-without-version-and-spec-rule RestoreCellFence invariant:SentStays 2
check restore-cell-fence-strict-agree RestoreCellFence invariant:ExactVerdict 2
check restore-cell-fence-without-epoch RestoreCellFence invariant:CompleteCellNotAhead 2
check restore-cell-fence-registration-deletable RestoreCellFence invariant:CompleteCellNotAhead 2
check restore-cell-fence-without-release-admission-old-write RestoreCellFence invariant:NoOldWriteAfterFence 2
check restore-cell-fence-registration-deletable-generation RestoreCellFence property:GenerationNeverDown 2
check restore-without-mode RestoreRecovery invariant:NoResurrection 2
check rebuild-without-identity RestoreRecovery invariant:NoResurrection 2
check rebuild-without-run-lost RestoreRecovery invariant:RunOnce 2

# Operator upgrade and downgrade in the middle of a rollout (phase 8 of #1062).
check operator-upgrade OperatorUpgrade pass 2
check operator-upgrade-witness OperatorUpgrade invariant:CanaryAcrossHandoffsUnreached 2
check operator-upgrade-without-lossless OperatorUpgrade invariant:AnalysisOnce 2
check operator-upgrade-without-required OperatorUpgrade invariant:WeightWithinStep 2
check operator-upgrade-without-persist-first OperatorUpgrade property:CanaryMonotone 2
check operator-upgrade-without-verbatim OperatorUpgrade invariant:SnapshotServed 2
check operator-upgrade-without-analysis-weight OperatorUpgrade invariant:AnalyzedAtWeight 2

# The delivery protocol, one mutant per guard.
check without-revision-check DeliveryProtocol invariant:NoRegressiveWrite 20
check without-tomb DeliveryProtocol invariant:NoForgottenCell 20
check without-observed-generation DeliveryProtocol invariant:NoFalseActivation 20
check without-status-sequence DeliveryProtocol property:ActivationOnLatestHealth 20
check without-current-revision DeliveryProtocol property:ActivationOfDesired 20
check without-serving-guard DeliveryProtocol invariant:ServingObjectsIntact 20
check without-compensation DeliveryProtocol invariant:ServedNeverCancelled 20
check without-ack-read-back DeliveryProtocol invariant:AckTruthful 20
check without-prepare-first DeliveryProtocol invariant:TrafficTargetIntact 20
check without-route-confirmation DeliveryProtocol invariant:TrafficTargetIntact 20
check without-delete-every-cell DeliveryProtocol invariant:NoForgottenCell 20
check without-confirm-all-cells DeliveryProtocol invariant:NoLeftoverAfterDelete 20
check without-retire-ahead DeliveryProgress property:Converges 20
check without-reg-tomb DeliveryProtocol invariant:NoLeftoverAfterDelete 20
check without-tomb-before-namespace DeliveryProtocol invariant:NoLeftoverAfterDelete 20
check without-close-on-tomb DeliveryProtocol property:NoLiveChildDeleted 20

if [ "$profile" = quick ]; then
  check safety DeliveryProtocol pass 30
  check safety-cell-lost DeliveryProtocol pass 30
  check progress DeliveryProgress pass 30
  check progress-broken DeliveryProgress pass 30
  check progress-cell-down DeliveryProgress property:DeletionCompletes 30
else
  check safety-flapping DeliveryProtocol pass 120
  check safety-deep DeliveryProtocol pass 240
  check progress-deep DeliveryProgress pass 240
  check progress-move DeliveryProgress pass 60
  check progress-return DeliveryProgress pass 120
  check apply-protocol-protection-deep ApplyProtocol pass 60
  check apply-protocol-pause-deep ApplyProtocol pass 60
  check status-version-liveness-deep StatusVersion pass 240
  check status-version-certification StatusVersion pass 60
  check status-version-certification-deep StatusVersion pass 240
  check status-version-certification-drops StatusVersion pass 240
  check status-version-certification-liveness-deep StatusVersion pass 240
  check restore-recovery-deep RestoreRecovery pass 60
  check restore-recovery-deep-runs RestoreRecovery pass 60
  # The fence per object at larger bounds. Two environments with two commands held each is
  # in no profile: TLC passed 490 million distinct states in four hours with its queue still
  # growing. two-environments-held checks that case with one held apply per environment.
  check restore-cell-fence-wide RestoreCellFence pass 30
  check restore-cell-fence-epochs RestoreCellFence pass 30
  check restore-cell-fence-two-environments RestoreCellFence pass 240
  # One report: with two, TLC did not finish in 60 minutes (see NoNewSessionAfterJudgment).
  check restore-cell-fence-two-environments-crash RestoreCellFence pass 240
  check restore-cell-fence-two-environments-held RestoreCellFence pass 30
fi

check cell-deadlines-two-cells-deep CellDeadlines pass 960 extended
check cell-deadlines-liveness-deep CellDeadlines pass 960 extended

if [ "$FORMAL_KEEP_LOGS" = true ] && [ -z "${FORMAL_LOG_DIR:-}" ]; then
  kept=$(mktemp -d)
  cp -r "$logs" "$kept/"
  echo "logs kept in ${kept}/logs"
fi

if [ -n "$selected_check" ] && [ "$matched" -eq 0 ]; then
  echo "FAIL  no check named ${selected_check} in profile ${profile}"
  failures=$((failures + 1))
elif [ "$listing" != true ] && [ "$ran" -eq 0 ]; then
  echo "FAIL  group ${group:-all} selects no check in profile ${profile}"
  failures=$((failures + 1))
fi

exit "$failures"
