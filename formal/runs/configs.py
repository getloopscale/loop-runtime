"""Writes the TLC configurations of formal/runs and the list of checks check.sh runs.

WorkflowRun.tla is checked in parts that each fit a CI job, one mutant per guard, and a
liveness profile; RunDeadline.tla and RunCommands.tla each have their protocol and their
mutants. Every configuration and every line of runs-checks.txt comes from here: change this
file and run it, never edit a configuration by hand.

Usage: configs.py          writes the configurations and runs-checks.txt next to this file
       configs.py --check  fails if what is committed differs from what this file writes
                           (check.sh runs it first, so a configuration edited by hand,
                           added or deleted fails the formal job)
"""
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
FILES = {}
CHECKS = []


def emit(name, text):
    FILES[name] = text

guards = """AdoptOnce StopBlocksRelease StartGate GateChecksJob SuccessNeedsComplete SuccessNeedsBound
SuccessNeedsPod SuccessNeedsIntact SuccessFirstRecorded CancelBlocksSuccess CancelBlocksJobFail
CancelBlocksDeadline CancelBlocksGrant GrantNeedsAdmitted CancelNeedsStop CancelNeedsNoJob
CancelNeedsOutcomes ReleaseNeedsStop ReleaseNeedsNoJob ReleaseNeedsOutcomes DeadlineNoEligible
DeadlineIntents DeadlinePods ResolveOutcomes ResolveIntents ResolveCond SealWaitsDeadline
CollectNeedsResolved KeyStaysOccupied RetryAfterTerminal RetryAfterRelease KeepWinner
StopKeepsCond GoneNeedsAdopted EmptyNeedsStop LostIsFinal LossRereadsStatus JobOwnedByRun CollectKeepsCond""".split()
invariants = """TypeOK OneTerminalEvent OneReleasedJobPerRun AdmittedAreBound RunningIsAdmitted
WinnerEligible FirstRecordedWins NoDecisionAfterCancel CancelledNoProgram CancelledNoReleasedJob
NoValidOutputLostToDeadline NoProvableSuccessResolved OneSuccessPerStage SuccessorFromWinner
ReservationCoversPods AuthorizedIsCovered ReservationCoversJob TerminalRunStoppedOrBound OneAttemptRuns RetryOnlyAfterTerminal NoEarlySeal
NoStrandedIntent SealHolds FailedOnlyFromObservedFailure LostProducerCannotFailDeadline LossIsFinal""".split()
actions = "StopPreservesProof StopInUnknownPreservesProof CancelChecksName LostChecksJob LossIsReal CollectPreservesProof".split()  # action properties, checked with the invariants
liveness = "CancelEnds ReservationReturns IntentsResolve DeadlineEnds ResidualJobGoes".split()
constrained = set()  # a constraint or reads at one moment remove behaviors, so they may only narrow a search for a violation
def cfg(name, comment, pods, attempts=1, creates=1, outputs=True, dark=False, outside=True, late=False, off=(),
        invs=invariants, props=None, constraint=None, acts=actions, split=True, symmetry=True):
    lines = [f"\\* {comment}", "CONSTANTS", f"  Pods = {{{', '.join(pods)}}}", f"  Attempts = {attempts}",
             f"  MaxCreates = {creates}", f"  Outputs = {'TRUE' if outputs else 'FALSE'}",
             f"  Dark = {'TRUE' if dark else 'FALSE'}", f"  Outside = {'TRUE' if outside else 'FALSE'}",
             f"  LateReports = {'TRUE' if late else 'FALSE'}", f"  SplitReads = {'TRUE' if split else 'FALSE'}"]
    lines += [f"  {g} = {'FALSE' if g in off else 'TRUE'}" for g in guards]
    if props:
        lines += ["SPECIFICATION LiveSpec", "PROPERTIES " + " ".join(props)]
    else:
        lines += ["SPECIFICATION Spec"]
        if len(pods) > 1 and symmetry: lines += ["SYMMETRY PodSymmetry"]
        lines += ["INVARIANTS " + " ".join(invs)]
        if acts: lines += ["PROPERTIES " + " ".join(acts)]
    if constraint:
        lines += ["CONSTRAINT " + constraint]
        constrained.add(name)
    if not split:
        constrained.add(name)
    lines += ["CHECK_DEADLOCK FALSE"]
    emit(name + ".cfg", "\n".join(lines) + "\n")
# The protocol, in parts that each fit CI. Everything at once has too many states for TLC (#1532):
# induction.sh checks its safety properties with an inductive invariant instead.
cfg("runs-outputs", "The protocol, every guard on: two producers of one Job and their outputs, nobody outside.",
    ["p1", "p2"], outside=False)
cfg("runs-outside", "The protocol, every guard on: two pods, a create sent twice, outside deletions of the Job and the WorkflowRun; no outputs.",
    ["p1", "p2"], creates=2, outputs=False)
cfg("runs-dark", "The protocol, every guard on: one producer with outputs, outside deletions, and its node cut off (or the pod removed by force) (deep profile only).",
    ["p1"], dark=True)
cfg("runs-retry", "The protocol, every guard on: one pod and a second attempt, its node cut off, nobody outside, no outputs (deep profile only; runs-retry-outputs adds the outputs).",
    ["p1"], attempts=2, outputs=False, dark=True, outside=False)
# runs-dark and runs-retry took 231s and 297s of TLC on run 52529082515 (2,434,544 and
# 3,936,596 distinct states) and moved to the deep profile. Quick checks a node cut off with
# outputs or with outside deletions, not both at once, and a second attempt without the node
# cut off: on 3 CPUs of the test runner host 15s, 22s and 64s.
cfg("runs-dark-without-outside", "The protocol, every guard on: one producer with outputs and its node cut off (or the pod removed by force), nobody outside.",
    ["p1"], dark=True, outside=False)
cfg("runs-dark-without-outputs", "The protocol, every guard on: one pod with no outputs, outside deletions, and its node cut off (or the pod removed by force).",
    ["p1"], dark=True, outputs=False)
cfg("runs-retry-without-dark", "The protocol, every guard on: one pod and a second attempt, no node cut off, nobody outside, no outputs.",
    ["p1"], attempts=2, outputs=False, outside=False)
cfg("runs-retry-outputs", "The protocol, every guard on: one producer with outputs and a second attempt, nobody outside (deep profile only).",
    ["p1"], attempts=2, outside=False)
cfg("runs-live-dark", "Liveness, every guard on: one producer with outputs and its node cut off, nobody outside, under fairness of every platform step.",
    ["p1"], dark=True, outside=False, props=liveness)
cfg("runs-live-outside", "Liveness, every guard on: one producer with outputs and outside deletions, no node cut off, under fairness of every platform step (deep profile only).",
    ["p1"], props=liveness)
# The quick check of liveness under outside deletions: runs-live-outside without the outputs.
# runs-live-outside took 1511s of TLC on a GitHub runner (569,144 distinct states, merge group
# run 52450276781), so it moved to the deep profile, whose host runs it with these constants.
# Without outputs the same check has 38,896 distinct states and took 96s on 2 CPUs of the test
# runner host. What it gives up: the liveness of upload intents (IntentsResolve), which needs
# outputs; without-grant-needs-admitted, a quick check of its own, keeps that mutant in CI.
cfg("runs-live-outside-alone", "Liveness, every guard on: one pod with no outputs and outside deletions, no node cut off, under fairness of every platform step.",
    ["p1"], outputs=False, props=liveness)
cfg("runs-live", "Liveness, every guard on: one producer with outputs, outside deletions and a node cut off (deep profile only).",
    ["p1"], dark=True, props=liveness)
# Liveness by pairs and triples of features (#1532, part (b) of the exit criterion of phase 6.1):
# every feature at once has too many states for TLC, so each pair and each triple of features
# runs on its own, with every other feature off, in the deep profile. The ones runs-live-dark
# (outputs, dark), runs-live-outside (outputs, outside), runs-live-late (creates, late) and
# runs-live (outputs, outside, dark) already check, with every other feature off, are not
# repeated.
#
# A second attempt (retry) is checked alone, in runs-live-retry, and left out of the pairs and
# triples. It adds no liveness behavior of its own: its run starts from the values Init gives the
# first (AbsentIsInit of WorkflowRunInduction.tla, which IndInv implies), and no step of one run
# reads the other run's variables but Retry, which reads only that the first ended (Failed or
# Cancelled) and gave its reservation back. With retry in a pair the state space does not fit:
# runs-live-pods-retry ran out of a 2 GB heap during the liveness check after 95 minutes, with
# 2.5 million distinct states found and 746 thousand left on the queue; with a 6.75 GB heap it
# filled 8 GB of disk after 129 minutes, with 4.9 million distinct states found and 1.3 million
# left on the queue, still growing. Neither run found a violation.
LIVE_FEATURES = {
    "outputs": dict(outputs=True),
    "pods": dict(pods=["p1", "p2"]),
    "retry": dict(attempts=2),
    "creates": dict(creates=2),
    "dark": dict(dark=True),
    "outside": dict(outside=True),
    "late": dict(late=True),
}
LIVE_PAIRS_ELSEWHERE = {("outputs", "dark"), ("outputs", "outside"), ("creates", "late")}
cfg("runs-live-retry", "Liveness, every guard on: one pod with no outputs and a second attempt, nobody outside, no node cut off (deep profile only).",
    ["p1"], attempts=2, outputs=False, outside=False, props=liveness)
LIVE_PAIRS = []
names = [n for n in LIVE_FEATURES if n != "retry"]
# The pairs CI checks, in the runs-live-outside job next to runs-live-outside-alone: creates and
# outside took 125s of TLC on 3 CPUs of the test runner host (66,244 distinct states).
QUICK_PAIRS = {"runs-live-creates-outside"}
for i, a in enumerate(names):
    for b in names[i + 1:]:
        if (a, b) in LIVE_PAIRS_ELSEWHERE:
            continue
        kw = dict(pods=["p1"], outputs=False, outside=False)
        kw.update(LIVE_FEATURES[a])
        kw.update(LIVE_FEATURES[b])
        pods = kw.pop("pods")
        name = f"runs-live-{a}-{b}"
        where = "quick profile" if name in QUICK_PAIRS else "deep profile only"
        cfg(name, f"Liveness, every guard on, with {a} and {b} and every other feature off ({where}).",
            pods, props=liveness, **kw)
        LIVE_PAIRS.append(name)
# Outputs with two pods do not fit with a third feature: the pair alone took 6 hours (5.2 million
# distinct states), and runs-live-outputs-pods-late and runs-live-outputs-pods-dark did not end in
# 600 minutes (7.4 and 6.9 million distinct states found, 1.8 and 2.0 million left on the queue),
# with no violation. Those four triples are left out.
LIVE_TRIPLES = []
for i, a in enumerate(names):
    for j, b in enumerate(names[i + 1:], i + 1):
        for c in names[j + 1:]:
            if {a, b, c} == {"outputs", "dark", "outside"} or {"outputs", "pods"} <= {a, b, c}:
                continue
            kw = dict(pods=["p1"], outputs=False, outside=False)
            for f in (a, b, c):
                kw.update(LIVE_FEATURES[f])
            pods = kw.pop("pods")
            name = f"runs-live-{a}-{b}-{c}"
            cfg(name, f"Liveness, every guard on, with {a}, {b} and {c} and every other feature off (deep profile only).",
                pods, props=liveness, **kw)
            LIVE_TRIPLES.append(name)
# Every feature at once, in TLC's simulation mode (#1532, part (c) of the exit criterion of phase
# 6.1): random behaviors to a large depth, checking every safety property. It proves nothing
# (induction.sh proves the safety properties for these constants); it is one more signal, and a
# violation it finds is a counterexample of the full model. Simulation takes no symmetry.
cfg("runs-simulate", "Every feature at once, every guard on, in simulation mode (deep profile only).",
    ["p1", "p2"], attempts=2, creates=2, dark=True, late=True, symmetry=False)
cfg("runs-simulate-live", "Liveness with every feature at once, every guard on, in simulation mode (deep profile only).",
    ["p1", "p2"], attempts=2, creates=2, dark=True, late=True, props=liveness)
# Reports that arrive late, after newer ones and after the cell changed: what the API decides
# on an absence (the bound Job, a Job at the run's name) rests on what the report says it was
# made after. No order between reports is assumed.
cfg("runs-late", "Late reports, every guard on: one pod, a create sent twice, outside deletions, a node cut off; no outputs.",
    ["p1"], creates=2, outputs=False, dark=True, late=True)
cfg("runs-late-outputs", "Late reports, every guard on: one producer with outputs and outside deletions.",
    ["p1"], late=True)
cfg("runs-live-late", "Liveness with late reports, every guard on: one pod, a create sent twice, nobody outside, no outputs; a Job a late create leaves at an ended run's name goes.",
    ["p1"], creates=2, outputs=False, outside=False, late=True, props=liveness)
# One mutant per guard: name -> (guards off, expected, kwargs, comment).
P1, P2 = ["p1"], ["p1", "p2"]
mutants = [
 ("without-adopt-once", ["AdoptOnce"], "invariant:OneReleasedJobPerRun", dict(pods=P1, outputs=False), "The WorkflowRun takes a later Job UID."),
 ("without-stop-blocks-release", ["StopBlocksRelease"], "invariant:CancelledNoReleasedJob", dict(pods=P1, outputs=False), "The operator unsuspends a Job created after the stop."),
 ("without-start-gate", ["StartGate"], "invariant:CancelledNoProgram", dict(pods=P1, outputs=False), "A pod runs the program without the API's admission."),
 ("without-gate-checks-job", ["GateChecksJob", "AdoptOnce"], "invariant:AdmittedAreBound", dict(pods=P2, outputs=False), "The gate admits a pod of another Job; with AdoptOnce on there is no other released Job, so both layers go."),
 ("without-success-needs-bound", ["SuccessNeedsBound", "GateChecksJob", "AdoptOnce"], "invariant:WinnerEligible", dict(pods=P2, constraint="MutantFocus"), "Success from a pod of another Job: the last of three layers, removed with the other two (AdmittedAreBound and OneReleasedJobPerRun check those); under MutantFocus, so the counterexample fits CI time."),
 ("without-success-needs-complete", ["SuccessNeedsComplete"], "invariant:WinnerEligible", dict(pods=P1), "Success without the Job's Complete."),
 ("without-success-needs-pod", ["SuccessNeedsPod"], "invariant:WinnerEligible", dict(pods=P2), "Success without the producer's succeeded outcome: one producer uploads and fails, another succeeds."),
 ("without-success-needs-intact", ["SuccessNeedsIntact"], "invariant:WinnerEligible", dict(pods=P1), "Success from content of another digest."),
 ("without-success-first-recorded", ["SuccessFirstRecorded"], "invariant:FirstRecordedWins", dict(pods=P2, outside=False), "A later output wins over an earlier one that can also win, nobody outside (without-success-first-recorded-outside, deep, adds outside deletions)."),
 ("without-cancel-blocks-success", ["CancelBlocksSuccess"], "invariant:NoDecisionAfterCancel", dict(pods=P1), "Cancelling lets success through."),
 ("without-cancel-blocks-job-fail", ["CancelBlocksJobFail"], "invariant:NoDecisionAfterCancel", dict(pods=P1, outputs=False), "Cancelling lets the Job's failure through."),
 ("without-cancel-blocks-deadline", ["CancelBlocksDeadline"], "invariant:NoDecisionAfterCancel", dict(pods=P1, outputs=False), "Cancelling lets the deadline's failure through."),
 ("without-cancel-blocks-grant", ["CancelBlocksGrant"], "invariant:NoDecisionAfterCancel", dict(pods=P1), "Cancelling lets an upload intent through."),
 ("without-grant-needs-admitted", ["GrantNeedsAdmitted"], "property:IntentsResolve", dict(pods=P1, props=["IntentsResolve"]), "An intent for a pod the API never admitted can never be resolved."),
 ("without-cancel-needs-stop", ["CancelNeedsStop", "EmptyNeedsStop"], "invariant:CancelledNoReleasedJob", dict(pods=P1, outputs=False), "Cancelled before the agent's stop; EmptyNeedsStop, which takes the name empty only from a report made after the stop, is a second layer and goes with it."),
 ("without-cancel-needs-no-job", ["CancelNeedsNoJob"], "property:CancelChecksName", dict(pods=P1, outputs=False), "Cancelled with a suspended Job left at the name."),
 ("without-cancel-needs-outcomes", ["CancelNeedsOutcomes"], "invariant:CancelledNoProgram", dict(pods=P1, outputs=False, dark=True), "Cancelled while an admitted pod's node is cut off."),
 ("without-cancel-needs-stop-bound", ["CancelNeedsStop", "EmptyNeedsStop"], "invariant:TerminalRunStoppedOrBound", dict(pods=P1, outputs=False), "Cancelled before the agent's stop, with no Job UID taken (EmptyNeedsStop, the second layer, goes with it)."),
 ("without-release-needs-stop", ["ReleaseNeedsStop", "CancelNeedsStop", "EmptyNeedsStop"], "invariant:ReservationCoversJob", dict(pods=P1, outputs=False), "The reservation goes before the agent's stop: a second layer (TerminalRunStoppedOrBound), removed with CancelNeedsStop, the layer under it, and EmptyNeedsStop, which also needs the stop."),
 ("without-release-needs-no-job", ["ReleaseNeedsNoJob"], "invariant:ReservationCoversJob", dict(pods=P1, outputs=False), "The reservation goes with a released Job left."),
 ("without-release-needs-outcomes", ["ReleaseNeedsOutcomes"], "invariant:ReservationCoversPods", dict(pods=P1, outputs=False, dark=True), "The reservation goes while an admitted pod's node is cut off."),
 ("without-release-needs-outcomes-authorized", ["ReleaseNeedsOutcomes"], "invariant:AuthorizedIsCovered", dict(pods=P1, outputs=False, dark=True), "The reservation goes while an admitted pod, its node cut off, has not received the answer that starts its program."),
 ("without-deadline-no-eligible", ["DeadlineNoEligible"], "invariant:NoValidOutputLostToDeadline", dict(pods=P1), "The deadline ignores a recorded eligible output."),
 ("without-deadline-intents", ["DeadlineIntents"], "invariant:NoValidOutputLostToDeadline", dict(pods=P1), "The deadline ignores an output the store accepted and nobody recorded yet."),
 ("without-deadline-pods", ["DeadlinePods"], "invariant:NoValidOutputLostToDeadline", dict(pods=P1), "The deadline ignores a producer whose success the API did not read yet."),
 ("without-deadline-pods-lost", ["DeadlinePods"], "invariant:LostProducerCannotFailDeadline", dict(pods=P2, dark=True, outside=False), "The deadline fails a run whose producer was fenced before its outcome was reported, instead of holding it as Unknown."),
 ("without-resolve-outcomes", ["ResolveOutcomes"], "invariant:NoProvableSuccessResolved", dict(pods=P1), "A resolution before an admitted pod's outcome."),
 ("without-resolve-intents", ["ResolveIntents"], "invariant:NoProvableSuccessResolved", dict(pods=P1), "A resolution with an output accepted and not recorded."),
 ("without-resolve-cond", ["ResolveCond"], "invariant:NoProvableSuccessResolved", dict(pods=P1), "A resolution while the Job's Complete can still be read."),
 ("without-seal-waits-deadline", ["SealWaitsDeadline"], "invariant:NoEarlySeal", dict(pods=P1), "The key of a producer that succeeded is sealed before its deadline ran out."),
 ("without-collect-needs-resolved", ["CollectNeedsResolved"], "invariant:NoStrandedIntent", dict(pods=P1), "The collection takes a key whose intent is open."),
 ("without-key-stays-occupied", ["KeyStaysOccupied"], "invariant:SealHolds", dict(pods=P1), "A sealed key empties and a late PUT lands."),
 ("without-retry-after-release", ["RetryAfterRelease"], "invariant:OneAttemptRuns", dict(pods=P1, attempts=2, outputs=False, dark=True), "A second attempt while the first one's node is cut off."),
 ("without-retry-after-terminal", ["RetryAfterTerminal", "RetryAfterRelease"], "invariant:RetryOnlyAfterTerminal", dict(pods=P1, attempts=2, outputs=False), "A second attempt before the first ended: release needs a terminal, so both layers go."),
 ("without-keep-winner", ["KeepWinner"], "invariant:SuccessorFromWinner", dict(pods=P1), "The collection deletes the winner."),
 ("without-gone-needs-adopted", ["GoneNeedsAdopted"], "property:LostChecksJob", dict(pods=P1, outputs=False, outside=False, late=True), "A report made before a Job was adopted arrives after the bind and shows the bound Job gone: the run is held as Unknown with its Job running."),
 ("without-empty-needs-stop", ["EmptyNeedsStop"], "invariant:CancelledNoReleasedJob", dict(pods=P1, creates=2, outputs=False, outside=False, late=True), "A report made before the stop shows the name empty and arrives once a Job was created and released: Cancelled with that Job running."),
 ("without-lost-is-final", ["LostIsFinal"], "invariant:NoEarlySeal", dict(pods=P1, late=True), "A Complete reported before the Job and the WorkflowRun's copy went arrives after the API recorded the loss and sealed a producer's key: the key may serve the run again."),
 ("without-lost-is-final-direct", ["LostIsFinal"], "invariant:LossIsFinal", dict(pods=P1, late=True, outputs=False), "A Complete reported before the Job went arrives after the API recorded the loss, and the API takes it."),
 ("without-loss-rereads-status", ["LossRereadsStatus"], "invariant:NoProvableSuccessResolved", dict(pods=P1), "The agent reads the WorkflowRun before the operator copies the Job's Complete to its status, and the name after someone deletes the Job: without reading the status again it reports the condition lost, and the owner resolves a success that the status still proves."),
 ("without-loss-rereads-status-direct", ["LossRereadsStatus"], "property:LossIsReal", dict(pods=P1, outputs=False), "The same two reads with no outputs: the API records the loss of a condition the status holds."),
 ("without-collect-keeps-cond", ["CollectKeepsCond"], "property:CollectPreservesProof", dict(pods=P1), "Someone outside deletes the WorkflowRun of a run whose Job is Complete and whose producer's output is recorded; the collector deletes the Job before the API reads its condition."),
 ("without-job-owned-by-run", ["JobOwnedByRun"], "property:ResidualJobGoes", dict(pods=P1, creates=2, outputs=False, outside=False, late=True, props=["ResidualJobGoes"]), "A create sent before the stop lands after the reservation went and the reconciliation ended: the Job stays at the name of an ended run."),
 ("without-stop-keeps-cond", ["StopKeepsCond"], "property:StopInUnknownPreservesProof", dict(pods=P1), "The stop of a run held as Unknown deletes the Job that is the last place its Complete can be read, after the WorkflowRun was deleted."),
]
# Guards about the agent's reports keep its reads at two moments; the other mutants read at one
# moment, a subset of the behaviors, so a violation they find is one of the full model and they
# fit CI time.
REPORT_GUARDS = {"GoneNeedsAdopted", "EmptyNeedsStop", "LostIsFinal", "LossRereadsStatus"}
# The mutant of SuccessFirstRecorded with outside deletions took 316s on run 52529082515; without
# them TLC finds the same violation in 35s on 3 CPUs of the test runner host. The one with outside
# deletions runs in the deep profile.
cfg("without-success-first-recorded-outside", "A later output wins over an earlier one that can also win, with outside deletions (deep profile only).",
    P2, off=["SuccessFirstRecorded"], invs=["TypeOK", "FirstRecordedWins"], acts=(), split=False)
for name, off, expected, kw, comment in mutants:
    kind, target = expected.split(":")
    kw.setdefault("split", bool(REPORT_GUARDS & set(off)))
    if kind == "invariant": kw.update(invs=["TypeOK", target], acts=())
    if kind == "property" and "props" not in kw: kw.update(invs=["TypeOK"], acts=[target])
    cfg(name, comment, off=off, **kw)
    CHECKS.append(("quick", name, "WorkflowRun", expected, 10))

# The inductive invariant of WorkflowRunInduction.tla, checked by Apalache (induction.sh) for the
# constants of the deep profile: two pods, two attempts, two creates in flight, outputs, a node
# cut off, outside deletions and late reports (every behavior of the parts above at once).
# Each safety mutant above must break the induction: with its guards off, Init => IndInv,
# IndInv /\ Next => IndInv' or IndInv /\ Next => ActionSafety fails. Mutants of a liveness
# property have nothing to break here.
INDUCTION_CONSTANTS = ["Outputs", "Dark", "Outside", "LateReports", "SplitReads"] + guards
SAFETY_ACTIONS = set(actions)


def cinit(op, off):
    lines = ['    /\\ Pods = {"p1", "p2"}', "    /\\ Attempts = 2", "    /\\ MaxCreates = 2"]
    lines += [f"    /\\ {c} = {'FALSE' if c in off else 'TRUE'}" for c in INDUCTION_CONSTANTS]
    return f"{op} ==\n" + "\n".join(lines) + "\n"


induction = [("Pass", "pass", "pass")]
seen_off = set()
for name, off, expected, kw, comment in mutants:
    kind, target = expected.split(":")
    if kind == "property" and target not in SAFETY_ACTIONS:
        continue
    if frozenset(off) in seen_off:
        continue
    seen_off.add(frozenset(off))
    induction.append(("".join(w.capitalize() for w in name.split("-")), name, "break"))
ops = {op: off for name, off, _, _, _ in mutants
       for op in ["".join(w.capitalize() for w in name.split("-"))]}
# Each lemma of WorkflowRunInduction.tla and one mutant that breaks it: with that mutant's guards
# off, IndInv /\ Next => Lemma' fails, so the lemma says something the guard is needed for. The
# matrix of every lemma against every mutant is in #1532; these are the checks CI keeps. Each
# lemma is also needed: IndInv without it is not inductive (induction.sh, needed:<Lemma>).
LEMMA_BREAKERS = {
    "WinnerFirst": "without-success-first-recorded",
    "StopEmptied": "without-stop-blocks-release",
    "LossStaysReal": "without-loss-rereads-status",
    "AbsentIsEmpty": "without-retry-after-release",
    "RunRecord": "without-cancel-blocks-success",
    "JobIdentity": "without-adopt-once",
    "PodOrder": "without-start-gate",
    "OutputOrder": "without-key-stays-occupied",
}
lemmas_line = re.search(r"^Lemmas == (.*)$", open(os.path.join(HERE, "WorkflowRunInduction.tla")).read(), re.M)
lemmas = [t.strip() for t in lemmas_line.group(1).split("/\\")]
if sorted(lemmas) != sorted(LEMMA_BREAKERS):
    sys.exit(f"configs.py: LEMMA_BREAKERS names {sorted(LEMMA_BREAKERS)}, but Lemmas in WorkflowRunInduction.tla is {lemmas}")
mutant_ops = {name: op for op, name, e in induction if e == "break"}
for lemma in lemmas:
    if LEMMA_BREAKERS[lemma] not in mutant_ops:
        sys.exit(f"configs.py: the breaker of {lemma}, {LEMMA_BREAKERS[lemma]}, is not a mutant of the induction")
emit("MCWorkflowRunInduction.tla",
     "---------------------- MODULE MCWorkflowRunInduction ----------------------\n"
     "\\* The constants of each Apalache check of WorkflowRunInduction.tla; written by configs.py,\n"
     "\\* never by hand.\n"
     "EXTENDS WorkflowRunInduction\n\n"
     "\\* Every safety property configs.py checks with TLC, and each action property over one step.\n"
     "Safety ==\n" + "".join(f"    /\\ {n}\n" for n in invariants)
     + "ActionSafety ==\n" + "".join(f"    /\\ {n}Step\n" for n in actions)
     + "IndInv == TypeInv /\\ Safety /\\ Lemmas\n"
     + "\\* IndInv without one lemma, which must not be inductive: each lemma is needed.\n"
     + "".join(f"IndInvWithout{l} == TypeInv /\\ Safety" + "".join(f" /\\ {o}" for o in lemmas if o != l) + "\n"
               for l in lemmas)
     + "\n"
     + "\n".join(cinit(op, () if op == "Pass" else ops[op]) for op, _, _ in induction)
     + "=============================================================================\n")
# Consequences of IndInv other checks rest on: each must hold in every state IndInv allows
# (induction.sh, implied:<Name>). AbsentIsInit is what the liveness of a second attempt needs.
INDUCTION_IMPLIED = ["AbsentIsInit"]
# The CI group of each check: the protocol with one breaker per lemma, and the mutants in three
# groups that each fit about fifteen minutes.
INDUCTION_MUTANT_GROUPS = 3
emit("induction-checks.txt",
     "# group constants mutant expected; written by configs.py, never by hand\n"
     + "".join(f"{'runs-induction' if e == 'pass' else f'runs-induction-mutants-{i % INDUCTION_MUTANT_GROUPS + 1}'} {op} {name} {e}\n"
               for i, (op, name, e) in enumerate(induction))
     + "".join(f"runs-induction {mutant_ops[LEMMA_BREAKERS[l]]} {LEMMA_BREAKERS[l]} lemma:{l}\n" for l in lemmas)
     + "".join(f"runs-induction Pass needs-{l} needed:{l}\n" for l in lemmas)
     + "".join(f"runs-induction Pass implies-{c} implied:{c}\n" for c in INDUCTION_IMPLIED))

# RunDeadline.tla.
def dcfg(name, comment, fresh=True, gap=True, once=True, per_slot=True,
         invs="TypeOK CreditIsObserved ExpiresOnCredit ReportCountsOnce", props="OneReportPerStamp"):
    emit(name + ".cfg", "\n".join([
        f"\\* {comment}", "CONSTANTS", "  MaxSlot = 6", "  Deadline = 2", "  MaxFlips = 2",
        f"  FreshCheck = {'TRUE' if fresh else 'FALSE'}", f"  GapResets = {'TRUE' if gap else 'FALSE'}", f"  ReportOnce = {'TRUE' if once else 'FALSE'}",
        f"  OneReportPerSlot = {'TRUE' if per_slot else 'FALSE'}",
        "SPECIFICATION Spec", "INVARIANTS " + invs] + (["PROPERTIES " + props] if props else [])
        + ["CHECK_DEADLOCK FALSE", ""]))
dcfg("runs-deadline", "The deadline clock, every guard on: two outages or recoveries of either service, late and repeated reports, skipped evaluations.")
dcfg("deadline-without-fresh-check", "A report made before an outage and delivered after it counts.", fresh=False, invs="TypeOK CreditIsObserved", props=None)
dcfg("deadline-without-gap-resets", "The first slot after a gap counts.", gap=False, invs="TypeOK CreditIsObserved", props=None)
dcfg("deadline-without-report-once", "A report delivered twice counts for two slots.", once=False, invs="TypeOK ReportCountsOnce", props=None)
dcfg("deadline-without-one-report-per-slot", "A second report of a slot shares the first one's stamp and is taken for it.", per_slot=False, invs="TypeOK", props="OneReportPerStamp")

# RunCommands.tla.
cguards = ["ReplayRecheck", "DigestChecked", "RetryKeepsPlacement", "PlacementEpoch", "AheadReReported", "OutboxUntilAck", "StaleIgnored"]
def ccfg(name, comment, off=(), spec="LiveSpec", invs=None, props=None):
    lines = [f"\\* {comment}", "CONSTANTS", "  Requests = {q1, q2}"]
    lines += [f"  {g} = {'FALSE' if g in off else 'TRUE'}" for g in cguards]
    lines += [f"SPECIFICATION {spec}"]
    if invs: lines += ["INVARIANTS " + invs]
    if props: lines += ["PROPERTIES " + props]
    lines += ["CHECK_DEADLOCK FALSE", ""]
    emit(name + ".cfg", "\n".join(lines))
ccfg("runs-commands", "Requests, placement and commands, every guard on: two concurrent requests, a link that loses messages.",
     invs="TypeOK OneRunPerIdentity ReplayMatchesContent RetryInCurrentPlacement FactIsApplied",
     props="FactNeverRegresses OldReportKeepsFact CommandsApplied StopFactAccepted")
ccfg("commands-without-replay-recheck", "Two requests that both read no record both insert.", ["ReplayRecheck"], "Spec", invs="TypeOK OneRunPerIdentity")
ccfg("commands-without-digest-checked", "A replay with another content gets the run back.", ["DigestChecked"], "Spec", invs="TypeOK ReplayMatchesContent")
ccfg("commands-without-retry-keeps-placement", "A retry goes to the old cell after a move.", ["RetryKeepsPlacement"], "Spec", invs="TypeOK RetryInCurrentPlacement")
ccfg("commands-without-placement-epoch", "A retry compares the cell only, and goes to the first attempt's cell after the placement moved away and back.", ["PlacementEpoch"], "Spec", invs="TypeOK RetryInCurrentPlacement")
ccfg("commands-without-ahead-rereported", "The API keeps the last ahead report to arrive and the agent reports once: an older report replaces a newer one before the acknowledgements.", ["AheadReReported"], props="StopFactAccepted")
ccfg("commands-without-outbox-until-ack", "A command leaves the outbox when sent, and a lost one is never sent again.", ["OutboxUntilAck"], props="CommandsApplied")
ccfg("commands-without-stale-ignored", "A repeated old report overwrites a newer one.", ["StaleIgnored"], "Spec", props="OldReportKeepsFact")

CHECKS += [
    ("quick", "runs-outputs", "WorkflowRun", "pass", 20),
    ("quick", "runs-outside", "WorkflowRun", "pass", 20),
    ("quick", "runs-dark-without-outside", "WorkflowRun", "pass", 10),
    ("quick", "runs-dark-without-outputs", "WorkflowRun", "pass", 10),
    ("quick", "runs-retry-without-dark", "WorkflowRun", "pass", 10),
    ("quick", "runs-late", "WorkflowRun", "pass", 10),
    ("quick", "runs-late-outputs", "WorkflowRun", "pass", 10),
    ("quick", "runs-live-dark", "WorkflowRun", "pass", 10),
    ("quick", "runs-live-outside-alone", "WorkflowRun", "pass", 10),
    ("quick", "runs-live-creates-outside", "WorkflowRun", "pass", 10),
    ("quick", "runs-live-late", "WorkflowRun", "pass", 15),
    ("quick", "deadline-without-fresh-check", "RunDeadline", "invariant:CreditIsObserved", 10),
    ("quick", "deadline-without-gap-resets", "RunDeadline", "invariant:CreditIsObserved", 10),
    ("quick", "deadline-without-report-once", "RunDeadline", "invariant:ReportCountsOnce", 10),
    ("quick", "deadline-without-one-report-per-slot", "RunDeadline", "property:OneReportPerStamp", 10),
    ("quick", "runs-deadline", "RunDeadline", "pass", 10),
    ("quick", "commands-without-replay-recheck", "RunCommands", "invariant:OneRunPerIdentity", 10),
    ("quick", "commands-without-digest-checked", "RunCommands", "invariant:ReplayMatchesContent", 10),
    ("quick", "commands-without-retry-keeps-placement", "RunCommands", "invariant:RetryInCurrentPlacement", 10),
    ("quick", "commands-without-placement-epoch", "RunCommands", "invariant:RetryInCurrentPlacement", 10),
    ("quick", "commands-without-ahead-rereported", "RunCommands", "property:StopFactAccepted", 10),
    ("quick", "commands-without-outbox-until-ack", "RunCommands", "property:CommandsApplied", 10),
    ("quick", "commands-without-stale-ignored", "RunCommands", "property:OldReportKeepsFact", 10),
    ("quick", "runs-commands", "RunCommands", "pass", 10),
    ("deep", "runs-dark", "WorkflowRun", "pass", 60),
    ("deep", "runs-retry", "WorkflowRun", "pass", 60),
    ("deep", "without-success-first-recorded-outside", "WorkflowRun", "invariant:FirstRecordedWins", 60),
    ("deep", "runs-retry-outputs", "WorkflowRun", "pass", 120),
    ("deep", "runs-live-outside", "WorkflowRun", "pass", 120),
    ("deep", "runs-live", "WorkflowRun", "pass", 600),
    ("deep", "runs-simulate", "WorkflowRun", "simulate:100000", 150),
    ("deep", "runs-simulate-live", "WorkflowRun", "simulate:5000", 150),
] + [("deep", name, "WorkflowRun", "pass", 600) for name in ["runs-live-retry"] + LIVE_PAIRS + LIVE_TRIPLES
       if name not in QUICK_PAIRS]
for scope, config, module, expected, minutes in CHECKS:
    if expected == "pass" and config in constrained:
        sys.exit(f"{config} expects a pass under a state constraint, which would hide behaviors")


def group_of(scope, config, module):
    """The CI job of a quick check: each fits about ten minutes on a GitHub runner.
    runs-live-outside-alone keeps the job name runs-live-outside, which ran the check with outputs
    before it moved to the deep profile."""
    if scope == "deep":
        return "-"
    # On pull request run 52764444163 runs-commands took 238s of its 294s budget, 70% of its
    # 7 minute step: commands-without-ahead-rereported (67s) and the quick mutants have a job each.
    if config == "commands-without-ahead-rereported":
        return "runs-commands-ahead"
    if module == "RunCommands" and config != "runs-commands":
        return "runs-commands-mutants"
    if module == "RunCommands":
        return "runs-commands"
    if module == "RunDeadline" or config == "runs-outputs":
        return "runs-outputs"
    if config in ("runs-outside", "runs-dark-without-outside", "runs-dark-without-outputs", "runs-retry-without-dark"):
        return "runs-core"
    # runs-late took 561s on run 52757599459 (runs-late-outputs 198s and runs-late 73s on run
    # 52764444163), and runs-live-outside 138s of its 210s budget: each check has a job now,
    # runs-live-creates-outside under its own name like the other liveness checks.
    if config == "runs-late":
        return "runs-late"
    if config == "runs-late-outputs":
        return "runs-late-outputs"
    if config == "runs-live-outside-alone":
        return "runs-live-outside"
    if config.startswith("runs-live-"):
        return config
    # The mutant of SuccessNeedsBound took 189s on run 52529082515 and needs outside deletions to
    # break (without them it passes), so it has a job of its own.
    if config == "without-success-needs-bound":
        return "runs-mutants-bound"
    if config.startswith("without-success-"):
        return "runs-mutants-success"
    return "runs-mutants"


# Checks that run on one TLC worker: with several workers, a liveness counterexample may
# interleave other steps differently from run to run, and these traces are quoted in reviews
# (check.sh also fixes TLC's fingerprint function and seed).
ONE_WORKER = {"commands-without-ahead-rereported"}

# Steps a mutant's counterexample must take in this order (trace-order.sh), where the trace is
# the finding a review quotes: the API kept the last ahead report to arrive, so the older one
# replaced the newer one before both acknowledgements (in either order) and the fact stayed old.
# A step without arguments matches the action with any arguments.
TRACES = {"commands-without-ahead-rereported": "ReportArrive(2),ReportArrive(1),AckArrive,AckArrive",
          # The Complete that becomes a loss: the read of the WorkflowRun comes before the copy of
          # the condition to its status, and the Job goes before the read of the name.
          "without-loss-rereads-status": "ReadRun,PersistCond,ExternalDelete,ObserveLost,Resolve"}
for config in TRACES:
    if not any(c == config and e != "pass" for _, c, _, e, _ in CHECKS):
        sys.exit(f"{config} has a trace but no check that expects a violation")

emit("runs-checks.txt",
     "# scope group config module expected minutes workers trace; written by configs.py, never by hand\n"
     + "".join(f"{s} {group_of(s, c, m)} {c} {m} {e} {n} {'1' if c in ONE_WORKER else 'auto'} {TRACES.get(c, '-')}\n"
               for s, c, m, e, n in CHECKS))


def committed(directory):
    names = [n for n in os.listdir(directory)
             if n.endswith(".cfg") or n in ("runs-checks.txt", "induction-checks.txt", "MCWorkflowRunInduction.tla")]
    return {n: open(os.path.join(directory, n)).read() for n in names}


if __name__ == "__main__":
    if sys.argv[1:] == ["--check"]:
        have = committed(HERE)
        wrong = sorted(n for n in set(have) | set(FILES) if have.get(n) != FILES.get(n))
        for n in wrong:
            state = "missing" if n not in have else "not written by configs.py" if n not in FILES else "differs"
            print(f"formal/runs/{n}: {state}; run formal/runs/configs.py and commit what it writes",
                  file=sys.stderr)
        sys.exit(1 if wrong else 0)
    if sys.argv[1:]:
        sys.exit("usage: configs.py [--check]")
    for n in committed(HERE):
        if n not in FILES:
            os.remove(os.path.join(HERE, n))
    for n, text in FILES.items():
        with open(os.path.join(HERE, n), "w") as f:
            f.write(text)
