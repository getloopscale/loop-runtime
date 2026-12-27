---------------------------- MODULE WorkflowRun ----------------------------
(***************************************************************************)
(* The single execution of an agentic workflow stage (a `run` component):  *)
(* the record in workflow_runs, the cell operator that owns the Job through *)
(* the WorkflowRun resource, the Job controller and its pods, the nodes    *)
(* they run on, the object store, the results service, and the decisions  *)
(* the API takes on the record.                                            *)
(*                                                                         *)
(* One workflow stage has up to two attempts. The second attempt is a new  *)
(* run that the owner starts after the first one ended without success; it *)
(* never reuses the first run's Job. A succeeded attempt writes the first  *)
(* run of the next stage, whose input is the winning output.               *)
(*                                                                         *)
(* Every API decision is one transaction under the run's row lock, so each *)
(* is one atomic action here. Nothing else is atomic with the API: a       *)
(* response may be lost or arrive late, a process may stop between two     *)
(* writes, and what the API learns of the cell are facts about identities  *)
(* that are never reused (a Job UID, a pod UID, the key of an attempt).    *)
(*                                                                         *)
(* Three things are kept apart for every pod: what its process really does *)
(* (pod), what the cluster can still show of it (seen, frozen while its   *)
(* node is cut off), and what the API holds (apiPod). A pod removed by     *)
(* force, or on a node that lost contact, may keep running; only evidence  *)
(* of a stop ends it for the platform: the phase the kubelet reported, or  *)
(* the fencing of its node (Fence), after which its outcome is "lost" if   *)
(* the kubelet never reported one. The Job's terminal condition is history *)
(* too: it can be read while the Job exists, or from the WorkflowRun's     *)
(* status once the operator copied it there, and is lost otherwise.        *)
(*                                                                         *)
(* The start gate: a pod's first step asks the API, which admits it only   *)
(* for a run Pending or Running and for the bound Job, and records it      *)
(* before it answers (AdmitCommit). The answer travels back (AdmitStart).  *)
(* An admitted pod counts as possibly running until its outcome is known.  *)
(*                                                                         *)
(* Outputs: the results service records a durable upload intent before it *)
(* hands out an authorization (Grant). Whoever holds the authorization may *)
(* PUT, more than once and at any later time, with a conditional create of *)
(* the attempt's own key (UploadSend, UploadLand). The service records     *)
(* what the key holds (RecordOutput), or takes the empty key with a        *)
(* conditional create of its own (SealSend, SealLand) and then marks the   *)
(* intent sealed (SealMark); it may stop between any two steps, and it     *)
(* reconciles by reading the key. A key, once taken, never empties: the    *)
(* collection replaces a losing output with a tombstone (KeyStaysOccupied). *)
(*                                                                         *)
(* The output deadline starts when the API sees the Job Complete. When it  *)
(* runs out is the clock's business (RunDeadline.tla): here it may run out *)
(* at any moment after it started (Expire), so no safety property here     *)
(* rests on time.                                                          *)
(*                                                                         *)
(* Each guard is a constant; a configuration with one guard off must fail  *)
(* on the property that guard protects (check.sh). Where a guard is        *)
(* implied by others, the implication is an invariant of its own, and the  *)
(* mutant turns off every layer of the chain.                              *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    \* @type: Set(Str);
    Pods,                \* pods one Job may create; symmetric, no pod is special
    \* @type: Int;
    Attempts,            \* 1 or 2: whether the owner may start a second attempt of the stage
    \* @type: Int;
    MaxCreates,          \* how many creates of the Job may be in flight at once
    \* @type: Bool;
    Outputs,             \* whether producers upload (FALSE only where outputs are not the subject)
    \* @type: Bool;
    Dark,                \* whether a node may lose contact (a pod removed by force behaves the same)
    \* @type: Bool;
    Outside,             \* whether someone outside may delete the Job or the WorkflowRun
    \* Guards.
    \* @type: Bool;
    AdoptOnce,           \* the WorkflowRun keeps the first Job UID it persisted
    \* @type: Bool;
    StopBlocksRelease,   \* the operator unsuspends a Job only while the run is not stopped
    \* @type: Bool;
    StartGate,           \* a pod runs the program only after the API admitted it
    \* @type: Bool;
    GateChecksJob,       \* the gate admits a pod of a Running run only for the bound Job
    \* @type: Bool;
    SuccessNeedsComplete,\* success needs the bound Job's Complete condition
    \* @type: Bool;
    SuccessNeedsBound,   \* success needs a producer of the bound Job
    \* @type: Bool;
    SuccessNeedsPod,     \* success needs a producer the API knows succeeded
    \* @type: Bool;
    SuccessNeedsIntact,  \* success needs content with the declared digest
    \* @type: Bool;
    SuccessFirstRecorded,\* the winner is the first output recorded among those that can win
    \* @type: Bool;
    CancelBlocksSuccess, \* Cancelling blocks success
    \* @type: Bool;
    CancelBlocksJobFail, \* Cancelling blocks the failure the Job's condition decides
    \* @type: Bool;
    CancelBlocksDeadline,\* Cancelling blocks the failure the output deadline decides
    \* @type: Bool;
    CancelBlocksGrant,   \* Cancelling blocks upload intents
    \* @type: Bool;
    GrantNeedsAdmitted,  \* an upload intent goes only to a pod the API admitted
    \* @type: Bool;
    CancelNeedsStop,     \* Cancelled needs the agent's stop of the run
    \* @type: Bool;
    CancelNeedsNoJob,    \* ... no Job at the run's name, released or not
    \* @type: Bool;
    CancelNeedsOutcomes, \* ... and the outcome of every admitted pod
    \* @type: Bool;
    ReleaseNeedsStop,    \* the reservation goes only after the agent's stop of the run
    \* @type: Bool;
    ReleaseNeedsNoJob,   \* ... with no Job at the run's name
    \* @type: Bool;
    ReleaseNeedsOutcomes,\* ... and with the outcome of every admitted pod
    \* @type: Bool;
    DeadlineNoEligible,  \* the deadline fails a run only with no eligible output recorded
    \* @type: Bool;
    DeadlineIntents,     \* ... with every upload intent resolved
    \* @type: Bool;
    DeadlinePods,        \* ... and with the outcome of every pod that held an intent known
    \* @type: Bool;
    ResolveOutcomes,     \* a resolution needs the outcome of every admitted pod
    \* @type: Bool;
    ResolveIntents,      \* ... every upload intent resolved
    \* @type: Bool;
    ResolveCond,         \* ... and no way left to prove the Job Complete with an eligible output
    \* @type: Bool;
    SealWaitsDeadline,   \* the key of a producer that succeeded is sealed only once its run can no
                         \* longer use it (deadline out, cancelled, ended, or Complete lost)
    \* @type: Bool;
    CollectNeedsResolved,\* the collection never touches a key whose intent is still open
    \* @type: Bool;
    KeyStaysOccupied,    \* a taken key never empties (no delete marker, no lifecycle expiry)
    \* @type: Bool;
    RetryAfterTerminal,  \* a new attempt starts only after the previous one failed or was cancelled
    \* @type: Bool;
    RetryAfterRelease,   \* ... and released its reservation
    \* @type: Bool;
    KeepWinner,          \* the collection keeps the winner a successor reads
    \* @type: Bool;
    StopKeepsCond,       \* the agent's stop keeps a bound Job whose terminal condition the API
                         \* has not read yet
    \* @type: Bool;
    LateReports,         \* whether a report of the cell may arrive late, after newer ones
    \* @type: Bool;
    SplitReads,          \* whether the agent reads the WorkflowRun and the name at two moments;
                         \* FALSE reads both at the moment of the report, a subset of the
                         \* behaviors (a ReadRun right before each report) that only mutants use
    \* @type: Bool;
    GoneNeedsAdopted,    \* a report shows the bound Job gone only if it was made after a Job was
                         \* adopted (the WorkflowRun persisted a Job UID, or was deleted)
    \* @type: Bool;
    EmptyNeedsStop,      \* a report shows the run's name empty only if it was made after the stop
    \* @type: Bool;
    LostIsFinal,         \* a terminal condition that arrives once the API recorded its loss is
                         \* ignored
    \* @type: Bool;
    LossRereadsStatus,   \* a report shows the bound Job's condition lost only from a status read
                         \* after the agent saw the Job gone
    \* @type: Bool;
    JobOwnedByRun,       \* the Job names the WorkflowRun as its owner, so the garbage collector
                         \* deletes it once the WorkflowRun is gone
    \* @type: Bool;
    CollectKeepsCond     \* the operator's finalizer on the Job holds the collector's deletion
                         \* while the Job is bound and the API has not read its terminal condition

Runs == {"a1", "a2"}
None == "none"
JobUIDs == {1, 2}
Open == {"Pending", "Running", "AwaitingOutput", "Unknown"}
Terminal == {"Succeeded", "Failed", "Cancelled"}
States == Open \cup Terminal \cup {"Absent", "Cancelling"}
Active == {"created", "running"}           \* a pod whose process has not ended
Final == {"succeeded", "failed", "refused"} \* phases that never change
\* Pods are interchangeable: TLC checks one state per permutation of them.
PodSymmetry == Permutations(Pods)

VARIABLES
    \* The API and its results service.
    \* @type: Str -> Str;
    st,             \* st[r]: the run's state in workflow_runs; "Absent" before it is recorded
    \* @type: Str -> Str;
    reason,         \* reason[r]: why a Failed run failed
    \* @type: Str -> Int;
    events,         \* events[r]: terminal events recorded for the run
    \* @type: Str -> Bool;
    cancelSeen,     \* cancelSeen[r]: the run passed through Cancelling
    \* @type: Str -> Int;
    apiJob,         \* apiJob[r]: the Job UID the API bound to the run, or 0
    \* @type: Str -> Str;
    apiCond,        \* apiCond[r]: the bound Job's terminal condition as the API read it
    \* @type: Str -> Bool;
    apiLost,        \* apiLost[r]: the API recorded that no terminal condition of the bound Job
                    \* can be read any more
    \* @type: Str -> (Str -> Str);
    apiPod,         \* apiPod[r][p]: None, "admitted", "succeeded", "failed" or "lost"
    \* @type: Str -> Bool;
    expired,        \* expired[r]: the output deadline ran out (RunDeadline.tla decides when)
    \* @type: Str -> (Str -> Str);
    intent,         \* intent[r][p]: None, "open", "recorded" or "sealed"
    \* @type: Bool;
    intentLate,     \* an intent was recorded after Cancelling
    \* @type: Str -> (Str -> Str);
    recorded,       \* recorded[r][p]: None, "ok" or "bad"; what the results service recorded
    \* @type: Str -> (Str -> Int);
    recOrder,       \* recOrder[r][p]: the position in which the output was recorded, or 0
    \* @type: Str -> Str;
    winner,         \* winner[r]: the pod whose output won, or None
    \* @type: Str -> Bool;
    reserved,       \* reserved[r]: the run's capacity reservation is held
    \* @type: Seq(Str);
    successor,      \* the next stage's run record: <<>> or the winning <<run, pod>>
    \* @type: Int;
    successors,     \* how many next-stage records were written
    \* @type: Str -> Bool;
    validAtTimeout, \* validAtTimeout[r]: a valid output was stored when the deadline failed r
    \* @type: Str -> Bool;
    provAtResolve,  \* provAtResolve[r]: a provable success existed when r was resolved
    \* The cell, Kubernetes, the nodes and the store.
    \* @type: Str -> Bool;
    wrGone,         \* wrGone[r]: someone outside deleted the WorkflowRun
    \* @type: Str -> Bool;
    crStop,         \* crStop[r]: the agent stopped the run (in the WorkflowRun, or by its label)
    \* @type: Str -> Int;
    crJob,          \* crJob[r]: the Job UID the WorkflowRun persisted, or 0
    \* @type: Str -> Str;
    crCond,         \* crCond[r]: the terminal condition of crJob the operator copied to the status
    \* @type: Str -> Int;
    jobAt,          \* jobAt[r]: the UID of the Job at the run's deterministic name, or 0
    \* @type: Str -> { held: Bool, name: Int, adopted: Bool, stopped: Bool, of: Int, cond: Str };
    late,           \* late[r]: a report of the cell still in flight, made earlier (NoPhoto: none)
    \* @type: Str -> { of: Int, adopted: Bool, stopped: Bool, status: Str };
    rd,             \* rd[r]: the agent's read of the WorkflowRun for its next report (NoRead: none)
    \* @type: Str -> Set(Int);
    created,        \* created[r]: Job UIDs ever created for the run
    \* @type: Str -> Int;
    createFlight,   \* createFlight[r]: create requests sent and not landed
    \* @type: Str -> Set(Int);
    unsuspended,    \* unsuspended[r]: Job UIDs a release patch landed on
    \* @type: Str -> Int;
    relFlight,      \* relFlight[r]: the Job UID a release patch is in flight for, or 0
    \* @type: <<Int, Str>> -> Str;
    jobCond,        \* jobCond[<<u, r>>]: "none", "complete" or "failed"; what really happened
    \* @type: Str -> (Str -> Str);
    pod,            \* pod[r][p]: the process: "none", "created", "running", "succeeded", "failed"
                    \* or "refused" (the gate said no; the program never ran)
    \* @type: Str -> (Str -> Int);
    podJob,         \* podJob[r][p]: the Job UID that created the pod, or 0
    \* @type: Str -> (Str -> Str);
    admitResp,      \* admitResp[r][p]: None, "grant" or "refuse"; the gate's answer in flight
    \* @type: Str -> (Str -> Bool);
    dark,           \* dark[r][p]: the pod's node lost contact (or the pod was removed by force)
    \* @type: Int;
    darks,          \* how many pods went dark (bounded)
    \* @type: Str -> (Str -> Str);
    seen,           \* seen[r][p]: the phase the cluster shows; frozen while dark, "lost" once fenced
    \* @type: Str -> (Str -> Set(Str));
    upFlight,       \* upFlight[r][p]: contents of PUTs in flight, a subset of {"ok", "bad"}
    \* @type: Str -> (Str -> Str);
    object,         \* object[r][p]: None, "ok", "bad", "sealed" or "tomb"; what the key holds
    \* @type: Str -> (Str -> Bool);
    sealFlight,     \* sealFlight[r][p]: the results service's conditional create is in flight
    \* @type: Str -> (Str -> Bool);
    sealWon         \* sealWon[r][p]: the service's own create holds the key (read back from it)

apiVars == <<st, reason, events, cancelSeen, apiJob, apiCond, apiLost, apiPod, expired, intent, intentLate,
             recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
             provAtResolve>>
cellVars == <<wrGone, crStop, crJob, crCond, jobAt, late, rd, created, createFlight, unsuspended, relFlight,
              jobCond>>
podVars == <<pod, podJob, admitResp, dark, darks, seen>>
storeVars == <<upFlight, object, sealFlight, sealWon>>
vars == <<apiVars, cellVars, podVars, storeVars>>

(***************************************************************************)
(* Helpers.                                                                *)
(***************************************************************************)

\* The process may be running the program, or may start it on an answer already sent.
MayRun(r, p) == pod[r][p] = "running" \/ (pod[r][p] = "created" /\ admitResp[r][p] = "grant")
Known(o) == o \in {"succeeded", "failed", "lost"}

\* A pod's process changes to phase x; the cluster shows it unless the node is cut off.
SetPod(r, p, x) ==
    /\ pod' = [pod EXCEPT ![r][p] = x]
    /\ seen' = [seen EXCEPT ![r][p] = IF dark[r][p] THEN @ ELSE x]

\* Graceful termination of the pods of run r that sel picks: it reaches only pods the cluster
\* can still talk to.
\* @type: (Str, (Str) => Bool) => Bool;
Kill(r, sel(_)) ==
    LET k(p) == sel(p) /\ ~dark[r][p] /\ pod[r][p] \in Active
    IN /\ pod' = [pod EXCEPT ![r] = [p \in Pods |-> IF k(p) THEN "failed" ELSE @[p]]]
       /\ seen' = [seen EXCEPT ![r] = [p \in Pods |-> IF k(p) THEN "failed" ELSE @[p]]]

(***************************************************************************)
(* Reports. The API learns what the cell holds from the agent's reports.   *)
(* A report shows the state of the cell when it was made, and may arrive   *)
(* late: after newer reports, and after the state changed (a retry of an   *)
(* old request). A decision on the absence of something (the bound Job, a  *)
(* Job at the run's name) may rest on such a report, so the report carries *)
(* what makes the absence a fact: whether it was made after a Job was      *)
(* adopted, and after the stop. A decision on a presence or on a fact that *)
(* never turns back (a Job UID persisted, a terminal condition, the        *)
(* WorkflowRun deleted, a pod's final phase) reads the cell as it is: a    *)
(* late report of it only says what was already true then.                 *)
(*                                                                         *)
(* The agent makes a report from reads of two objects, at two moments: the *)
(* WorkflowRun first (the Job UID it persisted, whether the run is stopped *)
(* and the condition copied to its status), then the run's name (the Job   *)
(* there and its condition). The cell may change between the two (ReadRun  *)
(* is one step, the report another). Reading the WorkflowRun first is what *)
(* makes "adopted" and "stopped" true when the name is read: neither turns *)
(* back. The condition is the other way round: the status may receive it   *)
(* after the first read and the Job may go before the second, so an empty  *)
(* name with an empty status is a loss only if the status, read again      *)
(* after the absence, is still empty (LossRereadsStatus). The re-read is   *)
(* part of the report step: once the bound Job is gone, its status never   *)
(* receives a condition (PersistCond reads the Job and writes the status   *)
(* in one step), so only the deletion of the WorkflowRun could fall        *)
(* between the two, and then the condition is unreadable when the report   *)
(* is made, which is what the report says.                                 *)
(*                                                                         *)
(* The agent knows the Job UID from the WorkflowRun, or, once the          *)
(* WorkflowRun is gone, from the API's stop command (Deliver), which       *)
(* carries the UID the API bound. It never learns a UID from an object     *)
(* that is gone.                                                           *)
(***************************************************************************)

\* A report: the UID at the run's name, whether a Job had been adopted, whether the agent had
\* stopped the run, and the terminal condition of the Job it reports on ("of"): "none" while it
\* has none, "unavailable" once neither the Job nor the WorkflowRun's status holds it. NoPhoto:
\* no report in flight.
NoPhoto == [held |-> FALSE, name |-> 0, adopted |-> FALSE, stopped |-> FALSE, of |-> 0, cond |-> "none"]
\* The agent's read of the WorkflowRun, or of the API's stop command once it is gone (the API
\* binds a Job only while Pending or Running, before any stop, so the UID it carries is final).
NoRead == [of |-> 0, adopted |-> FALSE, stopped |-> FALSE, status |-> "unread"]
ReadOf(r) == [of |-> IF ~wrGone[r] THEN crJob[r] ELSE IF crStop[r] THEN apiJob[r] ELSE 0, adopted |-> crJob[r] # 0 \/ wrGone[r],
              stopped |-> crStop[r], status |-> IF wrGone[r] THEN "none" ELSE crCond[r]]
\* The condition a report shows, from the read d of the WorkflowRun and the name read now.
\* @type: (Str, { of: Int, adopted: Bool, stopped: Bool, status: Str }) => Str;
ReportCond(r, d) ==
    IF d.of = 0 THEN "none"
    ELSE IF jobAt[r] = d.of THEN jobCond[<<d.of, r>>]
    ELSE IF d.status # "none" THEN d.status
    ELSE IF LossRereadsStatus /\ ~wrGone[r] /\ crJob[r] = d.of /\ crCond[r] # "none" THEN crCond[r]
    ELSE "unavailable"
Made(r) == [held |-> TRUE, name |-> jobAt[r], adopted |-> rd[r].adopted, stopped |-> rd[r].stopped,
            of |-> rd[r].of, cond |-> ReportCond(r, rd[r])]
\* A report made from reads at one moment (SplitReads off).
Now(r) == [held |-> TRUE, name |-> jobAt[r], adopted |-> ReadOf(r).adopted, stopped |-> ReadOf(r).stopped,
           of |-> ReadOf(r).of, cond |-> ReportCond(r, ReadOf(r))]
\* The agent can finish a report now, and the one it finishes.
CanReport(r) == IF SplitReads THEN rd[r] # NoRead ELSE st[r] # "Absent"
Fresh(r) == IF SplitReads THEN Made(r) ELSE Now(r)
\* The reports the API may act on now: the one the agent finishes now from its last read of the
\* WorkflowRun, and the late one in flight.
Reports(r) == (IF CanReport(r) THEN {Fresh(r)} ELSE {}) \cup (IF late[r] = NoPhoto THEN {} ELSE {late[r]})

\* A report shows the bound Job gone.
\* @type: (Str, { held: Bool, name: Int, adopted: Bool, stopped: Bool, of: Int, cond: Str }) => Bool;
ShowsGone(r, o) == o.name # apiJob[r] /\ (GoneNeedsAdopted => o.adopted)
\* A report shows the run's name empty.
\* @type: ({ held: Bool, name: Int, adopted: Bool, stopped: Bool, of: Int, cond: Str }) => Bool;
ShowsEmpty(o) == o.name = 0 /\ (EmptyNeedsStop => o.stopped)

\* Where the bound Job's terminal condition can still be read: the Job itself, or the
\* WorkflowRun's status. "unavailable" when neither holds it any more.
CondSource(r) ==
    IF apiJob[r] = 0 THEN "unavailable"
    ELSE IF jobAt[r] = apiJob[r] THEN jobCond[<<apiJob[r], r>>]
    ELSE IF ~wrGone[r] /\ crJob[r] = apiJob[r] /\ crCond[r] # "none" THEN crCond[r]
    ELSE "unavailable"

\* The API knows no terminal condition of the bound Job can be read: no Job is bound, or it
\* recorded the loss from a report (ObserveLost).
ApiCondLost(r) == apiJob[r] = 0 \/ apiLost[r]

\* The output of pod p of run r can win, as far as the API knows.
Eligible(r, p) ==
    /\ IF SuccessNeedsBound THEN apiJob[r] # 0 /\ podJob[r][p] = apiJob[r] ELSE TRUE
    /\ IF SuccessNeedsPod THEN apiPod[r][p] = "succeeded" ELSE TRUE
    /\ IF SuccessNeedsIntact THEN recorded[r][p] = "ok" ELSE recorded[r][p] # None

\* An output the store accepted from a producer that succeeded under the bound Job, whether
\* the results service recorded it yet or not, and whether anyone can still prove it or not.
ValidStored(r, p) ==
    /\ apiJob[r] # 0 /\ podJob[r][p] = apiJob[r]
    /\ pod[r][p] = "succeeded"
    /\ object[r][p] = "ok"

\* A success the platform can still prove: a valid output whose producer's success the cluster
\* shows (or will show once its node is back) and whose Job's Complete can still be read.
Provable(r) ==
    /\ \E p \in Pods : ValidStored(r, p) /\ seen[r][p] # "lost"
    /\ apiCond[r] = "complete" \/ CondSource(r) = "complete"

\* The key of pod p can no longer serve its run.
KeyOfNoUse(r) ==
    \/ expired[r]
    \/ st[r] \in {"Cancelling"} \cup Terminal
    \/ st[r] = "Unknown" /\ apiCond[r] = "none" /\ ApiCondLost(r)

Init ==
    /\ st = [r \in Runs |-> IF r = "a1" THEN "Pending" ELSE "Absent"]
    /\ reason = [r \in Runs |-> None]
    /\ events = [r \in Runs |-> 0]
    /\ cancelSeen = [r \in Runs |-> FALSE]
    /\ apiJob = [r \in Runs |-> 0]
    /\ apiCond = [r \in Runs |-> "none"]
    /\ apiLost = [r \in Runs |-> FALSE]
    /\ apiPod = [r \in Runs |-> [p \in Pods |-> None]]
    /\ expired = [r \in Runs |-> FALSE]
    /\ intent = [r \in Runs |-> [p \in Pods |-> None]]
    /\ intentLate = FALSE
    /\ recorded = [r \in Runs |-> [p \in Pods |-> None]]
    /\ recOrder = [r \in Runs |-> [p \in Pods |-> 0]]
    /\ winner = [r \in Runs |-> None]
    /\ reserved = [r \in Runs |-> r = "a1"]
    /\ successor = <<>>
    /\ successors = 0
    /\ validAtTimeout = [r \in Runs |-> FALSE]
    /\ provAtResolve = [r \in Runs |-> FALSE]
    /\ wrGone = [r \in Runs |-> FALSE]
    /\ crStop = [r \in Runs |-> FALSE]
    /\ crJob = [r \in Runs |-> 0]
    /\ crCond = [r \in Runs |-> "none"]
    /\ jobAt = [r \in Runs |-> 0]
    /\ late = [r \in Runs |-> NoPhoto]
    /\ rd = [r \in Runs |-> NoRead]
    /\ created = [r \in Runs |-> {}]
    /\ createFlight = [r \in Runs |-> 0]
    /\ unsuspended = [r \in Runs |-> {}]
    /\ relFlight = [r \in Runs |-> 0]
    /\ jobCond = [x \in JobUIDs \X Runs |-> "none"]
    /\ pod = [r \in Runs |-> [p \in Pods |-> "none"]]
    /\ podJob = [r \in Runs |-> [p \in Pods |-> 0]]
    /\ admitResp = [r \in Runs |-> [p \in Pods |-> None]]
    /\ dark = [r \in Runs |-> [p \in Pods |-> FALSE]]
    /\ darks = 0
    /\ seen = [r \in Runs |-> [p \in Pods |-> "none"]]
    /\ upFlight = [r \in Runs |-> [p \in Pods |-> {}]]
    /\ object = [r \in Runs |-> [p \in Pods |-> None]]
    /\ sealFlight = [r \in Runs |-> [p \in Pods |-> FALSE]]
    /\ sealWon = [r \in Runs |-> [p \in Pods |-> FALSE]]

(***************************************************************************)
(* The owner.                                                              *)
(***************************************************************************)

\* A new attempt of the stage: a new run, record, reservation and command in one transaction.
\* It never reuses the previous run's Job. (Placement and request identity: RunCommands.tla.)
Retry ==
    /\ Attempts = 2
    /\ st["a2"] = "Absent"
    /\ IF RetryAfterTerminal THEN st["a1"] \in {"Failed", "Cancelled"} ELSE st["a1"] # "Succeeded"
    /\ IF RetryAfterRelease THEN ~reserved["a1"] ELSE TRUE
    /\ st' = [st EXCEPT !["a2"] = "Pending"]
    /\ reserved' = [reserved EXCEPT !["a2"] = TRUE]
    /\ UNCHANGED <<reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate,
                   recorded, recOrder, winner, successor, successors, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

CancelRequest(r) ==
    /\ st[r] \in Open
    /\ st' = [st EXCEPT ![r] = "Cancelling"]
    /\ cancelSeen' = [cancelSeen EXCEPT ![r] = TRUE]
    /\ UNCHANGED <<reason, events, apiJob, apiCond, apiPod, expired, intent, intentLate, recorded,
                   recOrder, winner, reserved, successor, successors, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The owner resolves a run held as Unknown, only once nothing can still prove a success.
Resolve(r) ==
    /\ st[r] = "Unknown"
    /\ IF ResolveOutcomes THEN \A p \in Pods : apiPod[r][p] # "admitted" ELSE TRUE
    /\ IF ResolveIntents THEN \A p \in Pods : intent[r][p] # "open" ELSE TRUE
    /\ IF ResolveCond
         THEN /\ apiCond[r] = "complete" => ~\E p \in Pods : Eligible(r, p)
              /\ apiCond[r] = "none" => ApiCondLost(r)
         ELSE TRUE
    /\ st' = [st EXCEPT ![r] = "Failed"]
    /\ reason' = [reason EXCEPT ![r] = "resolved"]
    /\ events' = [events EXCEPT ![r] = @ + 1]
    /\ provAtResolve' = [provAtResolve EXCEPT ![r] = Provable(r)]
    /\ UNCHANGED <<cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate, recorded,
                   recOrder, winner, reserved, successor, successors, validAtTimeout, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

(***************************************************************************)
(* The agent and the operator in the cell.                                 *)
(***************************************************************************)

\* The API's stop obligation reaches the agent: for a cancelled, unknown or ended run. The agent
\* stops it in its WorkflowRun, or by the run's label and the admitted pod UIDs when the
\* WorkflowRun is gone.
Deliver(r) ==
    /\ st[r] \in {"Cancelling", "Unknown"} \cup Terminal /\ ~crStop[r]
    /\ crStop' = [crStop EXCEPT ![r] = TRUE]
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crJob, crCond, jobAt, created, createFlight, unsuspended,
                   relFlight, jobCond, podVars, storeVars>>

\* Sends a create of the Job, suspended, at the run's deterministic name. A timeout may make the
\* operator send a second one while the first is still in flight.
CreateSend(r) ==
    /\ st[r] # "Absent" /\ ~wrGone[r] /\ ~crStop[r] /\ jobAt[r] = 0 /\ createFlight[r] < MaxCreates
    /\ createFlight' = [createFlight EXCEPT ![r] = @ + 1]
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, jobAt, created, unsuspended, relFlight,
                   jobCond, podVars, storeVars>>

\* A create lands: a new Job at the name, or AlreadyExists when the name holds one.
CreateLand(r) ==
    /\ createFlight[r] > 0
    /\ createFlight' = [createFlight EXCEPT ![r] = @ - 1]
    /\ IF jobAt[r] = 0 /\ JobUIDs \ created[r] # {}
         THEN \E u \in JobUIDs \ created[r] :
                /\ jobAt' = [jobAt EXCEPT ![r] = u]
                /\ created' = [created EXCEPT ![r] = @ \cup {u}]
         ELSE UNCHANGED <<jobAt, created>>
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, unsuspended, relFlight, jobCond, podVars,
                   storeVars>>

\* Reads the name back, checks that the WorkflowRun owns the Job and persists its UID.
Adopt(r) ==
    /\ jobAt[r] # 0 /\ ~wrGone[r]
    /\ IF AdoptOnce THEN crJob[r] = 0 ELSE crJob[r] # jobAt[r]
    /\ crJob' = [crJob EXCEPT ![r] = jobAt[r]]
    /\ crCond' = [crCond EXCEPT ![r] = "none"]
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, jobAt, created, createFlight, unsuspended, relFlight,
                   jobCond, podVars, storeVars>>

\* Sends the patch that unsuspends the Job the WorkflowRun persisted, with its UID as the
\* precondition.
ReleaseSend(r) ==
    /\ crJob[r] # 0 /\ ~wrGone[r] /\ jobAt[r] = crJob[r] /\ crJob[r] \notin unsuspended[r]
    /\ relFlight[r] = 0
    /\ IF StopBlocksRelease THEN ~crStop[r] ELSE TRUE
    /\ relFlight' = [relFlight EXCEPT ![r] = crJob[r]]
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, jobAt, created, createFlight, unsuspended,
                   jobCond, podVars, storeVars>>

\* The patch lands on the Job with that UID, or fails its precondition.
ReleaseLand(r) ==
    /\ relFlight[r] # 0
    /\ relFlight' = [relFlight EXCEPT ![r] = 0]
    /\ IF jobAt[r] = relFlight[r]
         THEN unsuspended' = [unsuspended EXCEPT ![r] = @ \cup {relFlight[r]}]
         ELSE UNCHANGED unsuspended
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, jobAt, created, createFlight, jobCond,
                   podVars, storeVars>>

\* The operator copies the terminal condition of the Job it owns into the WorkflowRun's status.
PersistCond(r) ==
    /\ ~wrGone[r] /\ crJob[r] # 0 /\ jobAt[r] = crJob[r] /\ crCond[r] = "none"
    /\ jobCond[<<crJob[r], r>>] # "none"
    /\ crCond' = [crCond EXCEPT ![r] = jobCond[<<crJob[r], r>>]]
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, jobAt, created, createFlight, unsuspended,
                   relFlight, jobCond, podVars, storeVars>>

\* The Job at the run's name is the bound one, it holds a terminal condition, and the API has
\* not read it: the Job may be the last place that condition can be read (the WorkflowRun may
\* be gone), so the stop keeps it until the report of the condition is accepted.
CondUnread(r) ==
    /\ jobAt[r] # 0 /\ jobAt[r] = apiJob[r]
    /\ jobCond[<<jobAt[r], r>>] # "none" /\ apiCond[r] = "none"

\* A stopped run: the agent deletes the Job in the foreground and terminates the run's pods,
\* found by label and by the admitted UIDs, never by force. It reaches only pods it can talk to.
\* The stop is the API's obligation while the run holds its reservation: once the reservation is
\* released, the agent reconciles the run no more (RunRemoved and CollectJob take over).
StopRun(r) ==
    LET keep == StopKeepsCond /\ CondUnread(r) IN
    /\ crStop[r] /\ reserved[r]
    /\ (jobAt[r] # 0 /\ ~keep) \/ \E p \in Pods : ~dark[r][p] /\ pod[r][p] \in Active
    /\ jobAt' = IF keep THEN jobAt ELSE [jobAt EXCEPT ![r] = 0]
    /\ Kill(r, LAMBDA p : TRUE)
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, created, createFlight, unsuspended,
                   relFlight, jobCond, podJob, admitResp, dark, darks, storeVars>>

(***************************************************************************)
(* Kubernetes, the nodes and someone outside.                              *)
(***************************************************************************)

\* The Job controller creates a pod for a Job it released, possibly after the Job is gone.
PodCreate(r, p) ==
    /\ pod[r][p] = "none"
    /\ \E u \in unsuspended[r] :
        /\ jobCond[<<u, r>>] = "none"
        /\ podJob' = [podJob EXCEPT ![r][p] = u]
    /\ SetPod(r, p, "created")
    /\ UNCHANGED <<apiVars, cellVars, admitResp, dark, darks, storeVars>>

\* Without the gate, a created pod just runs the program.
StartUngated(r, p) ==
    /\ ~StartGate /\ pod[r][p] = "created" /\ admitResp[r][p] = None
    /\ SetPod(r, p, "running")
    /\ UNCHANGED <<apiVars, cellVars, podJob, admitResp, dark, darks, storeVars>>

\* The gate's answer reaches the pod: it starts the program, or exits without running it.
AdmitStart(r, p) ==
    /\ pod[r][p] = "created" /\ admitResp[r][p] # None
    /\ SetPod(r, p, IF admitResp[r][p] = "grant" THEN "running" ELSE "refused")
    /\ UNCHANGED <<apiVars, cellVars, podJob, admitResp, dark, darks, storeVars>>

PodEnd(r, p) ==
    /\ pod[r][p] = "running"
    /\ \E x \in {"succeeded", "failed"} : SetPod(r, p, x)
    /\ UNCHANGED <<apiVars, cellVars, podJob, admitResp, dark, darks, storeVars>>

\* A node loses contact with a pod still active, or someone removes the pod by force: the
\* process may keep running, and the cluster keeps showing what it showed last.
GoDark(r, p) ==
    /\ Dark /\ darks = 0 /\ ~dark[r][p] /\ pod[r][p] \in Active
    /\ dark' = [dark EXCEPT ![r][p] = TRUE]
    /\ darks' = darks + 1
    /\ UNCHANGED <<apiVars, cellVars, pod, podJob, admitResp, seen, storeVars>>

\* The node comes back and the kubelet reports the pod's real phase.
Heal(r, p) ==
    /\ dark[r][p]
    /\ dark' = [dark EXCEPT ![r][p] = FALSE]
    /\ seen' = [seen EXCEPT ![r][p] = pod[r][p]]
    /\ UNCHANGED <<apiVars, cellVars, pod, podJob, admitResp, darks, storeVars>>

\* Evidence that the node is stopped (the instance confirmed terminated, or a node-local watchdog
\* that kills workloads once it cannot renew its lease, past its deadline): the process ended.
\* Its outcome stays what the kubelet last reported if that was final, and is lost otherwise.
Fence(r, p) ==
    /\ dark[r][p]
    /\ dark' = [dark EXCEPT ![r][p] = FALSE]
    /\ pod' = [pod EXCEPT ![r][p] = IF @ \in Active THEN "failed" ELSE @]
    /\ seen' = [seen EXCEPT ![r][p] = IF @ \in Final THEN @ ELSE "lost"]
    /\ UNCHANGED <<apiVars, cellVars, podJob, admitResp, darks, storeVars>>

\* The Job's one terminal condition (completions 1, backoffLimit 0), from what the controller
\* sees: Complete after a pod it sees succeeded, Failed otherwise (a failed or refused pod, or
\* activeDeadlineSeconds). Either way it terminates the Job's other pods it can reach.
JobComplete(r) ==
    LET u == jobAt[r] IN
    /\ u \in unsuspended[r] /\ jobCond[<<u, r>>] = "none"
    /\ \E p \in Pods : seen[r][p] = "succeeded" /\ podJob[r][p] = u
    /\ jobCond' = [jobCond EXCEPT ![<<u, r>>] = "complete"]
    /\ Kill(r, LAMBDA p : podJob[r][p] = u)
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, jobAt, created, createFlight, unsuspended,
                   relFlight, podJob, admitResp, dark, darks, storeVars>>

JobFail(r) ==
    LET u == jobAt[r] IN
    /\ u \in unsuspended[r] /\ jobCond[<<u, r>>] = "none"
    /\ ~\E p \in Pods : seen[r][p] = "succeeded" /\ podJob[r][p] = u
    /\ jobCond' = [jobCond EXCEPT ![<<u, r>>] = "failed"]
    /\ Kill(r, LAMBDA p : podJob[r][p] = u)
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, jobAt, created, createFlight, unsuspended,
                   relFlight, podJob, admitResp, dark, darks, storeVars>>

\* Someone outside deletes the Job, terminating its pods or orphaning them.
ExternalDelete(r) ==
    LET u == jobAt[r] IN
    /\ Outside /\ u # 0
    /\ jobAt' = [jobAt EXCEPT ![r] = 0]
    /\ \/ Kill(r, LAMBDA p : podJob[r][p] = u)
       \/ UNCHANGED <<pod, seen>>
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, created, createFlight, unsuspended,
                   relFlight, jobCond, podJob, admitResp, dark, darks, storeVars>>

\* Someone outside deletes the WorkflowRun past its finalizer, and its status with it. The
\* operator then creates and releases nothing more for the run.
ExternalDeleteRun(r) ==
    /\ Outside /\ st[r] # "Absent" /\ ~wrGone[r]
    /\ wrGone' = [wrGone EXCEPT ![r] = TRUE]
    /\ UNCHANGED <<apiVars, late, rd, crStop, crJob, crCond, jobAt, created, createFlight, unsuspended,
                   relFlight, jobCond, podVars, storeVars>>

\* The run's reconciliation ended (its reservation is released): the operator removes the
\* WorkflowRun's finalizer and the WorkflowRun goes.
RunRemoved(r) ==
    /\ st[r] \in Terminal /\ ~reserved[r] /\ ~wrGone[r]
    /\ wrGone' = [wrGone EXCEPT ![r] = TRUE]
    /\ UNCHANGED <<apiVars, late, rd, crStop, crJob, crCond, jobAt, created, createFlight, unsuspended,
                   relFlight, jobCond, podVars, storeVars>>

\* The garbage collector deletes a Job whose owner, the WorkflowRun, is gone, in the
\* background: it terminates the Job's pods it can reach. A create that lands after the
\* WorkflowRun went makes a Job with the same owner, which goes the same way. The operator's
\* finalizer holds the deletion of the bound Job while the API has not read its terminal
\* condition (CollectKeepsCond), the same rule as the stop's (StopKeepsCond); only someone
\* outside who removes the finalizer by force deletes it earlier (ExternalDelete).
CollectJob(r) ==
    LET u == jobAt[r] IN
    /\ JobOwnedByRun /\ wrGone[r] /\ u # 0
    /\ CollectKeepsCond => ~CondUnread(r)
    /\ jobAt' = [jobAt EXCEPT ![r] = 0]
    /\ Kill(r, LAMBDA p : podJob[r][p] = u)
    /\ UNCHANGED <<apiVars, late, rd, wrGone, crStop, crJob, crCond, created, createFlight, unsuspended,
                   relFlight, jobCond, podJob, admitResp, dark, darks, storeVars>>

(***************************************************************************)
(* The store.                                                              *)
(***************************************************************************)

\* Whoever holds the authorization sends a PUT, a conditional create of the attempt's key: the
\* producer, a renewal, or a copy used after the producer ended.
UploadSend(r, p) ==
    /\ Outputs /\ intent[r][p] # None
    /\ \E c \in {"ok", "bad"} \ upFlight[r][p] : upFlight' = [upFlight EXCEPT ![r][p] = @ \cup {c}]
    /\ UNCHANGED <<apiVars, cellVars, podVars, object, sealFlight, sealWon>>

\* A PUT lands: it creates the object, or fails because the key is taken.
UploadLand(r, p) ==
    /\ \E c \in upFlight[r][p] :
        /\ upFlight' = [upFlight EXCEPT ![r][p] = @ \ {c}]
        /\ IF object[r][p] = None THEN object' = [object EXCEPT ![r][p] = c] ELSE UNCHANGED object
    /\ UNCHANGED <<apiVars, cellVars, podVars, sealFlight, sealWon>>

\* The results service's own conditional create lands, or fails because the key is taken.
SealLand(r, p) ==
    /\ sealFlight[r][p]
    /\ sealFlight' = [sealFlight EXCEPT ![r][p] = FALSE]
    /\ IF object[r][p] = None
         THEN /\ object' = [object EXCEPT ![r][p] = "sealed"]
              /\ sealWon' = [sealWon EXCEPT ![r][p] = TRUE]
         ELSE UNCHANGED <<object, sealWon>>
    /\ UNCHANGED <<apiVars, cellVars, podVars, upFlight>>

\* Without KeyStaysOccupied: a lifecycle rule or a delete without a version leaves a delete
\* marker, and the key is empty again.
KeyEmpties(r, p) ==
    /\ ~KeyStaysOccupied /\ object[r][p] \in {"sealed", "tomb"}
    /\ object' = [object EXCEPT ![r][p] = None]
    /\ UNCHANGED <<apiVars, cellVars, podVars, upFlight, sealFlight, sealWon>>

(***************************************************************************)
(* The API and its results service, each step under the run's row lock.   *)
(***************************************************************************)

\* A report carries the Job UID the WorkflowRun persisted; the API binds it, only while Pending.
Bind(r) ==
    /\ st[r] = "Pending"
    /\ \E o \in Reports(r) : o.of # 0 /\ apiJob' = [apiJob EXCEPT ![r] = o.of]
    /\ st' = [st EXCEPT ![r] = "Running"]
    /\ UNCHANGED <<reason, events, cancelSeen, apiCond, apiPod, expired, intent, intentLate, recorded,
                   recOrder, winner, reserved, successor, successors, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The start gate: a created pod asks; the API records its answer before sending it. It admits
\* a pod of a run Pending (binding the pod's Job) or Running with that Job.
AdmitCommit(r, p) ==
    /\ StartGate /\ pod[r][p] = "created" /\ admitResp[r][p] = None
    /\ LET ok == \/ st[r] = "Pending"
                 \/ st[r] = "Running" /\ (GateChecksJob => apiJob[r] = podJob[r][p])
       IN IF ok
            THEN /\ admitResp' = [admitResp EXCEPT ![r][p] = "grant"]
                 /\ apiPod' = [apiPod EXCEPT ![r][p] = "admitted"]
                 /\ IF st[r] = "Pending"
                      THEN /\ apiJob' = [apiJob EXCEPT ![r] = podJob[r][p]]
                           /\ st' = [st EXCEPT ![r] = "Running"]
                      ELSE UNCHANGED <<apiJob, st>>
            ELSE /\ admitResp' = [admitResp EXCEPT ![r][p] = "refuse"]
                 /\ UNCHANGED <<apiPod, apiJob, st>>
    /\ UNCHANGED <<reason, events, cancelSeen, apiCond, expired, intent, intentLate, recorded,
                   recOrder, winner, reserved, successor, successors, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, pod, podJob, dark, darks, seen, storeVars>>

\* The cell reported an admitted pod's outcome: the final phase the cluster shows, or "lost"
\* once its node was fenced before the kubelet reported one.
ObservePod(r, p) ==
    /\ apiPod[r][p] = "admitted" /\ seen[r][p] \in {"succeeded", "failed", "lost"}
    /\ apiPod' = [apiPod EXCEPT ![r][p] = seen[r][p]]
    /\ UNCHANGED <<st, reason, events, cancelSeen, apiJob, apiCond, expired, intent, intentLate,
                   recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
                   provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* A report shows that no terminal condition of the bound Job can be read: the Job is gone and
\* the WorkflowRun's status does not hold one. The API records it; it never turns back.
ObserveLost(r) ==
    /\ apiJob[r] # 0 /\ apiCond[r] = "none" /\ ~apiLost[r]
    /\ \E o \in Reports(r) : o.of = apiJob[r] /\ o.cond = "unavailable"
    /\ apiLost' = [apiLost EXCEPT ![r] = TRUE]
    /\ UNCHANGED <<st, reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate,
                   recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
                   provAtResolve>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* A report of the bound Job's terminal condition, from the Job or from the WorkflowRun's status;
\* once the API recorded the condition lost, a later one is ignored (LostIsFinal).
ObserveCond(r) ==
    /\ apiCond[r] = "none" /\ apiJob[r] # 0
    /\ IF LostIsFinal THEN ~apiLost[r] ELSE TRUE
    /\ \E o \in Reports(r) :
        /\ o.of = apiJob[r] /\ o.cond \in {"complete", "failed"}
        /\ apiCond' = [apiCond EXCEPT ![r] = o.cond]
    /\ UNCHANGED <<st, reason, events, cancelSeen, apiJob, apiPod, expired, intent, intentLate,
                   recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
                   provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The results service records an upload intent, then hands out the authorization.
Grant(r, p) ==
    /\ Outputs
    /\ IF CancelBlocksGrant THEN st[r] \in {"Running", "AwaitingOutput"}
                            ELSE st[r] \in {"Running", "AwaitingOutput", "Cancelling"}
    /\ IF GrantNeedsAdmitted THEN apiPod[r][p] = "admitted" ELSE pod[r][p] # "none"
    /\ intent[r][p] = None
    /\ intent' = [intent EXCEPT ![r][p] = "open"]
    /\ intentLate' = (intentLate \/ cancelSeen[r])
    /\ UNCHANGED <<st, reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, recorded,
                   recOrder, winner, reserved, successor, successors, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* Reads the key back and records the producer's output, in the order outputs are recorded.
RecordOutput(r, p) ==
    /\ intent[r][p] = "open" /\ object[r][p] \in {"ok", "bad"}
    /\ recorded' = [recorded EXCEPT ![r][p] = object[r][p]]
    /\ recOrder' = [recOrder EXCEPT ![r][p] =
                      1 + Cardinality({q \in Pods : recOrder[r][q] # 0})]
    /\ intent' = [intent EXCEPT ![r][p] = "recorded"]
    /\ UNCHANGED <<st, reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, intentLate,
                   winner, reserved, successor, successors, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The pod's outcome is known and its key is empty: the service sends its own conditional create.
SealSend(r, p) ==
    /\ intent[r][p] = "open" /\ object[r][p] = None /\ ~sealFlight[r][p]
    /\ Known(apiPod[r][p])
    /\ IF SealWaitsDeadline THEN apiPod[r][p] = "succeeded" => KeyOfNoUse(r) ELSE TRUE
    /\ sealFlight' = [sealFlight EXCEPT ![r][p] = TRUE]
    /\ UNCHANGED <<apiVars, cellVars, podVars, upFlight, object, sealWon>>

\* Reads the key back and finds the service's own create: the intent is sealed.
SealMark(r, p) ==
    /\ intent[r][p] = "open" /\ object[r][p] = "sealed" /\ sealWon[r][p]
    /\ intent' = [intent EXCEPT ![r][p] = "sealed"]
    /\ UNCHANGED <<st, reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, intentLate,
                   recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
                   provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The bound Job is Complete: the output deadline starts. A run held as Unknown moves on when
\* the report of the Job's completion arrives after the report of its loss.
ObserveComplete(r) ==
    /\ st[r] = "Running" \/ (st[r] = "Unknown" /\ ~expired[r])
    /\ apiCond[r] = "complete"
    /\ st' = [st EXCEPT ![r] = "AwaitingOutput"]
    /\ UNCHANGED <<reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate,
                   recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
                   provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The output deadline ran out (when is RunDeadline.tla's business).
Expire(r) ==
    /\ st[r] = "AwaitingOutput" /\ ~expired[r]
    /\ expired' = [expired EXCEPT ![r] = TRUE]
    /\ UNCHANGED <<st, reason, events, cancelSeen, apiJob, apiCond, apiPod, intent, intentLate,
                   recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
                   provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* A report shows the Job the API bound gone (GoneNeedsAdopted: one made once a Job was
\* adopted) and no terminal of it can be read yet, or the WorkflowRun of a run not yet complete
\* is gone. Nothing is recreated; the agent stops the run (Deliver).
Lost(r) ==
    /\ apiCond[r] = "none"
    /\ \/ st[r] = "Running" /\ \E o \in Reports(r) : ShowsGone(r, o)
       \/ st[r] \in {"Pending", "Running"} /\ wrGone[r]
    /\ st' = [st EXCEPT ![r] = "Unknown"]
    /\ UNCHANGED <<reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate,
                   recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
                   provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The deadline ran out and would fail the run, but a producer that held an intent was fenced
\* before its outcome was reported: whether its output is valid can never be known. The run is
\* held as Unknown for the owner to resolve.
EvidenceLost(r) ==
    /\ st[r] = "AwaitingOutput" /\ expired[r]
    /\ ~\E p \in Pods : Eligible(r, p)
    /\ \A p \in Pods : intent[r][p] # "open"
    /\ \A p \in Pods : intent[r][p] # None => Known(apiPod[r][p])
    /\ \E p \in Pods : intent[r][p] # None /\ apiPod[r][p] = "lost"
    /\ st' = [st EXCEPT ![r] = "Unknown"]
    /\ UNCHANGED <<reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate,
                   recorded, recOrder, winner, reserved, successor, successors, validAtTimeout,
                   provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* An earlier recorded output that can still win (or might, once its producer's outcome comes)
\* goes before p.
EarlierContender(r, p) ==
    \E q \in Pods :
        /\ q # p /\ recOrder[r][q] # 0 /\ recOrder[r][q] < recOrder[r][p]
        /\ recorded[r][q] = "ok" /\ podJob[r][q] = apiJob[r]
        /\ apiPod[r][q] \in {"admitted", "succeeded"}

\* Success: the first eligible output wins, with one event, and only success writes the next
\* stage's record, whose input is the winner. The next stage's record is unique per workflow
\* and stage, so a second insert fails the transaction.
Succeed(r, p) ==
    /\ IF CancelBlocksSuccess THEN st[r] \in {"AwaitingOutput", "Unknown"}
                              ELSE st[r] \in {"AwaitingOutput", "Unknown", "Cancelling"}
    /\ IF SuccessNeedsComplete THEN apiCond[r] = "complete" ELSE TRUE
    /\ Eligible(r, p)
    /\ IF SuccessFirstRecorded THEN ~EarlierContender(r, p) ELSE TRUE
    /\ successor = <<>>
    /\ st' = [st EXCEPT ![r] = "Succeeded"]
    /\ winner' = [winner EXCEPT ![r] = p]
    /\ events' = [events EXCEPT ![r] = @ + 1]
    /\ successor' = <<r, p>>
    /\ successors' = successors + 1
    /\ UNCHANGED <<reason, cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate,
                   recorded, recOrder, reserved, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

FailJob(r) ==
    /\ IF CancelBlocksJobFail THEN st[r] \in {"Running", "Unknown"}
                              ELSE st[r] \in {"Running", "Unknown", "Cancelling"}
    /\ apiCond[r] = "failed"
    /\ st' = [st EXCEPT ![r] = "Failed"]
    /\ reason' = [reason EXCEPT ![r] = "job"]
    /\ events' = [events EXCEPT ![r] = @ + 1]
    /\ UNCHANGED <<cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate, recorded,
                   recOrder, winner, reserved, successor, successors, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The output deadline ran out. It decides only what its guards allow: no eligible output, every
\* intent resolved, and the outcome of every pod that held an intent known (and not lost).
OutputDeadline(r) ==
    /\ IF CancelBlocksDeadline THEN st[r] = "AwaitingOutput"
                               ELSE st[r] \in {"AwaitingOutput", "Cancelling"}
    /\ expired[r]
    /\ IF DeadlineNoEligible THEN ~\E p \in Pods : Eligible(r, p) ELSE TRUE
    /\ IF DeadlineIntents THEN \A p \in Pods : intent[r][p] # "open" ELSE TRUE
    /\ IF DeadlinePods THEN \A p \in Pods : intent[r][p] # None =>
                                apiPod[r][p] \in {"succeeded", "failed"}
                       ELSE TRUE
    /\ st' = [st EXCEPT ![r] = "Failed"]
    /\ reason' = [reason EXCEPT ![r] = "deadline"]
    /\ events' = [events EXCEPT ![r] = @ + 1]
    /\ validAtTimeout' = [validAtTimeout EXCEPT ![r] = \E p \in Pods : ValidStored(r, p)]
    /\ UNCHANGED <<cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate, recorded,
                   recOrder, winner, reserved, successor, successors, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The cell reported the stopped run: no Job at its name (EmptyNeedsStop: in a report made after
\* the stop), and the outcome of every admitted pod.
CancelConfirm(r) ==
    /\ st[r] = "Cancelling"
    /\ IF CancelNeedsStop THEN crStop[r] ELSE TRUE
    /\ IF CancelNeedsNoJob THEN \E o \in Reports(r) : ShowsEmpty(o) ELSE TRUE
    /\ IF CancelNeedsOutcomes THEN \A p \in Pods : apiPod[r][p] # "admitted" ELSE TRUE
    /\ st' = [st EXCEPT ![r] = "Cancelled"]
    /\ events' = [events EXCEPT ![r] = @ + 1]
    /\ UNCHANGED <<reason, cancelSeen, apiJob, apiCond, apiPod, expired, intent, intentLate, recorded,
                   recOrder, winner, reserved, successor, successors, validAtTimeout, provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* The reservation goes once the run ended and the cell reported it stopped; never by age.
ReleaseReservation(r) ==
    /\ reserved[r] /\ st[r] \in Terminal
    /\ IF ReleaseNeedsStop THEN crStop[r] ELSE TRUE
    /\ IF ReleaseNeedsNoJob THEN \E o \in Reports(r) : ShowsEmpty(o) ELSE TRUE
    /\ IF ReleaseNeedsOutcomes THEN \A p \in Pods : apiPod[r][p] # "admitted" ELSE TRUE
    /\ reserved' = [reserved EXCEPT ![r] = FALSE]
    /\ UNCHANGED <<st, reason, events, cancelSeen, apiJob, apiCond, apiPod, expired, intent,
                   intentLate, recorded, recOrder, winner, successor, successors, validAtTimeout,
                   provAtResolve, apiLost>>
    /\ UNCHANGED <<cellVars, podVars, storeVars>>

\* After the terminal, a losing output is replaced by a tombstone, so the key stays taken.
CollectOutput(r, p) ==
    /\ st[r] \in Terminal /\ object[r][p] \in {"ok", "bad"}
    /\ IF KeepWinner THEN winner[r] # p ELSE TRUE
    /\ IF CollectNeedsResolved THEN intent[r][p] # "open" ELSE TRUE
    /\ object' = [object EXCEPT ![r][p] = "tomb"]
    /\ UNCHANGED <<apiVars, cellVars, podVars, upFlight, sealFlight, sealWon>>

\* The agent reads the WorkflowRun (or, once it is gone, the API's stop command) for its next
\* report.
ReadRun(r) ==
    /\ SplitReads /\ st[r] # "Absent"
    /\ rd' = [rd EXCEPT ![r] = ReadOf(r)]
    /\ UNCHANGED <<apiVars, wrGone, crStop, crJob, crCond, jobAt, late, created, createFlight, unsuspended,
                   relFlight, jobCond, podVars, storeVars>>

\* The agent makes a report that will arrive late; a late report stops arriving when its
\* retries end.
ReportLate(r) ==
    /\ LateReports /\ CanReport(r) /\ late[r] = NoPhoto
    /\ late' = [late EXCEPT ![r] = Fresh(r)]
    /\ UNCHANGED <<apiVars, rd, wrGone, crStop, crJob, crCond, jobAt, created, createFlight, unsuspended,
                   relFlight, jobCond, podVars, storeVars>>
ReportLateEnds(r) ==
    /\ late[r] # NoPhoto
    /\ late' = [late EXCEPT ![r] = NoPhoto]
    /\ UNCHANGED <<apiVars, rd, wrGone, crStop, crJob, crCond, jobAt, created, createFlight, unsuspended,
                   relFlight, jobCond, podVars, storeVars>>

Next ==
    \/ Retry
    \/ \E r \in Runs :
        \/ CancelRequest(r) \/ Resolve(r) \/ Deliver(r)
        \/ CreateSend(r) \/ CreateLand(r) \/ Adopt(r) \/ ReleaseSend(r) \/ ReleaseLand(r)
        \/ PersistCond(r) \/ StopRun(r)
        \/ JobComplete(r) \/ JobFail(r) \/ ExternalDelete(r) \/ ExternalDeleteRun(r)
        \/ Bind(r) \/ ObserveCond(r) \/ ObserveLost(r) \/ ObserveComplete(r) \/ Expire(r) \/ Lost(r)
        \/ EvidenceLost(r) \/ FailJob(r) \/ OutputDeadline(r) \/ CancelConfirm(r)
        \/ ReleaseReservation(r) \/ ReadRun(r) \/ ReportLate(r) \/ ReportLateEnds(r)
        \/ RunRemoved(r) \/ CollectJob(r)
        \/ \E p \in Pods :
            \/ PodCreate(r, p) \/ StartUngated(r, p) \/ AdmitCommit(r, p) \/ AdmitStart(r, p)
            \/ PodEnd(r, p) \/ GoDark(r, p) \/ Heal(r, p) \/ Fence(r, p) \/ ObservePod(r, p)
            \/ UploadSend(r, p) \/ UploadLand(r, p) \/ SealLand(r, p) \/ KeyEmpties(r, p)
            \/ Grant(r, p) \/ RecordOutput(r, p) \/ SealSend(r, p) \/ SealMark(r, p)
            \/ Succeed(r, p) \/ CollectOutput(r, p)

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Liveness (runs-live.cfg): every step of the platform is taken when it   *)
(* stays possible, and a node cut off is eventually fenced or comes back. *)
(* The world's own choices (outside deletions, a node going dark, a PUT)   *)
(* get no fairness.                                                        *)
(***************************************************************************)

\* Each step of the platform gets weak fairness of its own.
LiveSpec ==
    /\ Spec
    /\ \A r \in Runs :
        /\ WF_vars(Deliver(r)) /\ WF_vars(CreateLand(r)) /\ WF_vars(Adopt(r))
        /\ WF_vars(ReleaseLand(r)) /\ WF_vars(PersistCond(r)) /\ WF_vars(StopRun(r))
        /\ WF_vars(Bind(r)) /\ WF_vars(ObserveCond(r)) /\ WF_vars(ObserveLost(r)) /\ WF_vars(ObserveComplete(r))
        /\ WF_vars(Expire(r)) /\ WF_vars(Lost(r)) /\ WF_vars(EvidenceLost(r))
        /\ WF_vars(FailJob(r)) /\ WF_vars(OutputDeadline(r)) /\ WF_vars(CancelConfirm(r))
        /\ WF_vars(ReleaseReservation(r)) /\ WF_vars(JobComplete(r)) /\ WF_vars(JobFail(r))
        /\ WF_vars(ReadRun(r)) /\ WF_vars(RunRemoved(r)) /\ WF_vars(CollectJob(r))
    /\ \A r \in Runs, p \in Pods :
        /\ WF_vars(AdmitCommit(r, p)) /\ WF_vars(AdmitStart(r, p)) /\ WF_vars(ObservePod(r, p))
        /\ WF_vars(RecordOutput(r, p)) /\ WF_vars(Succeed(r, p)) /\ WF_vars(SealSend(r, p)) /\ WF_vars(SealLand(r, p))
        /\ WF_vars(SealMark(r, p)) /\ WF_vars(UploadLand(r, p)) /\ WF_vars(Fence(r, p))
        /\ WF_vars(PodEnd(r, p))

\* A cancelled run ends Cancelled; an ended run gives its reservation back; every intent ends
\* recorded or sealed; a run whose deadline ran out ends.
CancelEnds == \A r \in Runs : st[r] = "Cancelling" ~> st[r] = "Cancelled"
ReservationReturns == \A r \in Runs : st[r] \in Terminal ~> ~reserved[r]
IntentsResolve == \A r \in Runs, p \in Pods : intent[r][p] = "open" ~> intent[r][p] # "open"
DeadlineEnds == \A r \in Runs : (st[r] = "AwaitingOutput" /\ expired[r]) ~> st[r] \notin {"AwaitingOutput"}

(***************************************************************************)
(* Safety properties.                                                      *)
(***************************************************************************)

TypeOK ==
    /\ st \in [Runs -> States]
    /\ events \in [Runs -> 0..3]
    /\ successors \in 0..2
    /\ crJob \in [Runs -> {0} \cup JobUIDs]
    /\ jobAt \in [Runs -> {0} \cup JobUIDs]
    /\ late \in [Runs -> {NoPhoto} \cup [held : {TRUE}, name : {0} \cup JobUIDs, adopted : BOOLEAN, stopped : BOOLEAN,
                                          of : {0} \cup JobUIDs, cond : {"none", "complete", "failed", "unavailable"}]]
    /\ rd \in [Runs -> {NoRead} \cup [of : {0} \cup JobUIDs, adopted : BOOLEAN, stopped : BOOLEAN,
                                      status : {"none", "complete", "failed"}]]
    /\ apiPod \in [Runs -> [Pods -> {None, "admitted", "succeeded", "failed", "lost"}]]
    /\ object \in [Runs -> [Pods -> {None, "ok", "bad", "sealed", "tomb"}]]

\* A run has exactly one terminal event once it ended, and none before.
OneTerminalEvent == \A r \in Runs : events[r] = IF st[r] \in Terminal THEN 1 ELSE 0

\* At most one Job of a run is ever released: a second Job may be created by a create sent
\* again after a timeout, and it is never released.
OneReleasedJobPerRun == \A r \in Runs : Cardinality(unsuspended[r]) <= 1

\* Every pod the API admitted belongs to the bound Job (what makes SuccessNeedsBound a second
\* layer here; the SQL check of the Job UID is the layer that guards it in the implementation).
AdmittedAreBound == \A r \in Runs, p \in Pods : apiPod[r][p] # None => podJob[r][p] = apiJob[r]

\* Only an admitted pod runs the program (what makes the "no pod running" clause of the stop
\* report a second layer).
RunningIsAdmitted == \A r \in Runs, p \in Pods : MayRun(r, p) => apiPod[r][p] # None

\* The winning output belongs to a pod that succeeded under the bound Job, which is Complete,
\* with content of the declared digest, and no output recorded before it could also win.
WinnerEligible ==
    \A r \in Runs : st[r] = "Succeeded" =>
        /\ winner[r] # None
        /\ apiJob[r] # 0 /\ jobCond[<<apiJob[r], r>>] = "complete"
        /\ podJob[r][winner[r]] = apiJob[r]
        /\ pod[r][winner[r]] = "succeeded"
        /\ recorded[r][winner[r]] = "ok"
FirstRecordedWins ==
    \A r \in Runs : st[r] = "Succeeded" =>
        ~\E q \in Pods :
            /\ recOrder[r][q] # 0 /\ recOrder[r][q] < recOrder[r][winner[r]]
            /\ recorded[r][q] = "ok" /\ podJob[r][q] = apiJob[r] /\ apiPod[r][q] = "succeeded"

\* A run that passed through Cancelling never succeeds or fails, and no intent follows it.
NoDecisionAfterCancel ==
    /\ \A r \in Runs : cancelSeen[r] => st[r] \in {"Cancelling", "Cancelled"}
    /\ ~intentLate

\* Cancelled means nothing of the run runs the program or will, and no released Job of the run
\* is left that could create pods.
CancelledNoProgram == \A r \in Runs, p \in Pods : st[r] = "Cancelled" => ~MayRun(r, p)
CancelledNoReleasedJob == \A r \in Runs : st[r] = "Cancelled" => jobAt[r] \notin unsuspended[r]

\* The deadline never fails a run while an output the store accepted from a producer that
\* succeeded under the bound Job exists, recorded or not.
NoValidOutputLostToDeadline == \A r \in Runs : reason[r] = "deadline" => ~validAtTimeout[r]

\* A resolution never discards a success the platform can still prove.
NoProvableSuccessResolved == \A r \in Runs : reason[r] = "resolved" => ~provAtResolve[r]

\* One success per workflow stage, one next-stage record, written only by success and reading
\* the winner, whose object the collection keeps.
OneSuccessPerStage == Cardinality({r \in Runs : st[r] = "Succeeded"}) <= 1
SuccessorFromWinner ==
    /\ successors <= 1
    /\ successor # <<>> =>
        /\ st[successor[1]] = "Succeeded"
        /\ winner[successor[1]] = successor[2]
        /\ object[successor[1]][successor[2]] = "ok"

\* The program runs only under the run's reservation, a released Job exists only under it, and
\* the attempts of a stage never run at the same time.
ReservationCoversPods == \A r \in Runs, p \in Pods : MayRun(r, p) => reserved[r]
\* The case of M05 in the review: a pod the API admitted whose answer is still on its way, so the
\* program has not started yet, is covered by the reservation like a running one.
AuthorizedIsCovered ==
    \A r \in Runs, p \in Pods : pod[r][p] = "created" /\ admitResp[r][p] = "grant" => reserved[r]
ReservationCoversJob == \A r \in Runs : jobAt[r] \in unsuspended[r] => reserved[r]
\* A terminal run is stopped, has lost its WorkflowRun, or already holds a Job UID (AdoptOnce
\* keeps it). The operator may still adopt a Job after the terminal when the run is stopped, but
\* never releases it (StopBlocksRelease). This is why ReleaseNeedsStop is a second layer for
\* ReservationCoversJob: ReleaseNeedsNoJob and AdoptOnce leave no Job to release after a release.
TerminalRunStoppedOrBound ==
    \A r \in Runs : st[r] \in Terminal => crStop[r] \/ wrGone[r] \/ crJob[r] # 0
OneAttemptRuns == ~((\E p \in Pods : MayRun("a1", p)) /\ (\E p \in Pods : MayRun("a2", p)))
RetryOnlyAfterTerminal == st["a2"] # "Absent" => st["a1"] \in {"Failed", "Cancelled"}

\* A state constraint some mutants use to reach their counterexample in CI time: no cancellation,
\* no Unknown, no expired deadline and no outside deletion of the WorkflowRun. A constraint only
\* removes behaviors, so a violation found under it is a violation of the full model; it is never
\* used where the expected result is a pass.
MutantFocus ==
    \A r \in Runs : ~cancelSeen[r] /\ ~wrGone[r] /\ ~expired[r] /\ st[r] # "Unknown"

\* A run fails only on a failure the platform observed: the bound Job's Failed condition, or a
\* deadline that ran out with the outcome of every producer that held an intent known and not
\* lost (a lost one makes the run Unknown), or the owner's resolution of an Unknown run.
FailedOnlyFromObservedFailure ==
    \A r \in Runs : st[r] = "Failed" =>
        \/ reason[r] = "job" /\ apiCond[r] = "failed"
        \/ reason[r] = "deadline" /\
             \A p \in Pods : intent[r][p] # None => apiPod[r][p] \in {"succeeded", "failed"}
        \/ reason[r] = "resolved"

\* The agent's stop never destroys the last proof of a success: a success provable before the
\* stop is provable after it.
StopPreservesProof == [][\A r \in Runs : Provable(r) /\ StopRun(r) => Provable(r)']_vars

\* The case of N01 in the second review: the stop of a run held as Unknown after the WorkflowRun
\* was deleted keeps a success that was provable.
\* The collection of a Job whose WorkflowRun is gone never destroys the last proof of a success.
CollectPreservesProof == [][\A r \in Runs : Provable(r) /\ CollectJob(r) => Provable(r)']_vars

StopInUnknownPreservesProof ==
    [][\A r \in Runs : st[r] = "Unknown" /\ wrGone[r] /\ Provable(r) /\ StopRun(r) => Provable(r)']_vars

\* The deadline never fails a run whose producer that held an intent was fenced before its
\* outcome was reported: that run is held as Unknown.
LostProducerCannotFailDeadline ==
    \A r \in Runs : reason[r] = "deadline" =>
        ~\E p \in Pods : intent[r][p] # None /\ apiPod[r][p] = "lost"

\* Cancelled is confirmed only with no Job at the run's name, or on a late report that showed it
\* empty after the stop: a create still in flight may have put a Job there since, which stays
\* suspended (StopBlocksRelease) and which the agent deletes (ResidualJobGoes).
CancelChecksName == [][\A r \in Runs : CancelConfirm(r) =>
    \/ jobAt[r] = 0
    \/ late[r].held /\ late[r].name = 0 /\ late[r].stopped /\ jobAt[r] \notin unsuspended[r]]_vars

\* A Job left at the name of an ended run is deleted, whatever the run ended as.
ResidualJobGoes == \A r \in Runs : [](st[r] \in Terminal => <>(jobAt[r] = 0))

\* A run is held as Unknown for a lost Job only when the bound Job is gone (or the WorkflowRun).
LostChecksJob == [][\A r \in Runs : Lost(r) => jobAt[r] # apiJob[r] \/ wrGone[r]]_vars

\* The API records a Job's condition lost only when it is: neither the Job nor the WorkflowRun's
\* status holds it.
LossIsReal == [][\A r \in Runs : ObserveLost(r) => CondSource(r) = "unavailable"]_vars

\* Once the API recorded a Job's condition lost, no condition read later replaces it: the
\* loss is final, whatever was sealed or resolved on it.
LossIsFinal == \A r \in Runs : apiLost[r] => apiCond[r] = "none"

\* A producer that succeeded keeps its key until its run can no longer use it.
NoEarlySeal ==
    \A r \in Runs, p \in Pods :
        sealFlight[r][p] /\ apiPod[r][p] = "succeeded" => KeyOfNoUse(r)

\* Every open intent can still end recorded or sealed, and a sealed key stays sealed.
NoStrandedIntent ==
    \A r \in Runs, p \in Pods : intent[r][p] = "open" => object[r][p] \in {None, "ok", "bad", "sealed"}
SealHolds == \A r \in Runs, p \in Pods : intent[r][p] = "sealed" => object[r][p] = "sealed"

=============================================================================
