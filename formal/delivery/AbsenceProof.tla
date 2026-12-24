---------------------------- MODULE AbsenceProof ----------------------------
(***************************************************************************)
(* Proof that an environment's namespace is empty when it is gone (#1180). *)
(*                                                                         *)
(* One namespace of an environment. Writers:                               *)
(* - fenced writers (the operator, cert-manager, ESO): the barrier puts    *)
(*   each admitted write on record, and refuses new ones once the record   *)
(*   is closed; a write admitted earlier can still be stored at any later *)
(*   time, the namespace already gone included (the API server stores a    *)
(*   CREATE admitted before the deletion into a namespace that no longer   *)
(*   exists);                                                              *)
(* - unfenced writers (the workload controllers): nothing records their   *)
(*   writes. Their objects name a root as owner by UID, so the garbage     *)
(*   collector removes one stored after the namespace is gone, unless      *)
(*   UnfencedOwned is FALSE.                                               *)
(* The namespace lifecycle admission refuses CREATEs once the namespace    *)
(* is not active. The namespace controller deletes the namespace's content *)
(* while it terminates; it finalizes the namespace only after a check that *)
(* found nothing left, and a write stored between that check and the       *)
(* finalization is an orphan.                                              *)
(*                                                                         *)
(* The operator's listing RoleBinding carries a finalizer only the        *)
(* operator removes (CheckHold), so the namespace controller cannot find   *)
(* the namespace empty while it is held. The operator releases it once it  *)
(* has seen the namespace terminating, the record closed with nothing      *)
(* pending (CheckDrain), and, listing through the binding, nothing left    *)
(* (CheckList). It puts the release on record (MarkRelease), then removes   *)
(* the finalizer (RemoveFinalizer), in two steps that a restart can part,  *)
(* and declares the environment absent once both are done. Without the     *)
(* hold (CheckHold FALSE), the old proof took the namespace's 404 as       *)
(* absence, and so does the model.                                         *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
    MaxFenced,      \* bound on fenced writes admitted
    MaxUnfenced,    \* bound on unfenced writes admitted
    UnfencedOwned,  \* an unfenced writer's object names its root as owner by UID
    CheckHold,      \* the listing RoleBinding holds the namespace until released
    CheckDrain,     \* the operator releases only after the record drained
    CheckList,      \* the operator releases only after its listing found nothing
    LateHold,       \* the hold's own CREATE is still in flight when the model starts (#1202)
    CanRecreate,    \* the operator creates a gone namespace again to collect what it holds
    CheckRecreateClosed, \* ... only once the environment's record is closed and drained
    RecreateLabel,  \* "cleanup", or "env" if it carries the environment's label
    CheckRecreateOnRecord, \* each CREATE of the namespace again is a pending attempt on record (#1236)
    MaxRecreate,    \* bound on the CREATEs of the namespace again admitted
    CheckProofStable, \* the proof is refused if the record changed since the pass first read it (#1236)
    StaleAdmission, \* admission reads the namespace from the API server's cache, which can still hold
                    \* the namespace gone before when the name is created again (#1249)
    CheckSystemLive, \* the cleanup admission reads the namespace from the API server, not its cache,
                    \* for the CREATEs it is sent in a namespace (#1249, #1298)
    CheckLateLive,  \* ... for the CREATE of a user neither fenced nor a system creator (#1322)
    StaleUnlabeled, \* the cache can show the namespace gone before with neither label (#1322)
    CheckSystemFenced, \* the barrier puts those controllers' CREATEs in the environment's namespace on
                    \* record, and refuses them once the record is closed (#1235)
    CheckSystemFencedAgain, \* ... in the namespace created again too, where its live read finds the
                    \* environment's label
    CleanupSelection \* which registrations send the cleanup admission a CREATE in a namespace, each
                    \* chosen on its own read of the API server's namespace cache (#1298): "marked",
                    \* one that selects the cleanup label; "labels", that one and then one that
                    \* selects the environment's label; "name", one that reads no label

VARIABLES
    phase,        \* "active", "terminating" or "gone"
    closed,       \* the environment's record is closed: the barrier admits nothing
    fAdmitted,    \* fenced writes admitted so far
    fPending,     \* fenced writes admitted and not ended (pending on the record)
    uAdmitted,    \* unfenced writes admitted so far
    uPending,     \* unfenced writes admitted and not ended
    fObjects,     \* fenced objects in the namespace (the binding aside)
    uObjects,     \* unfenced objects in the namespace
    fOrphans,     \* fenced objects left in etcd after the namespace was gone
    uOrphans,     \* unfenced objects left after the namespace was gone, not collected
    binding,      \* "held", "released" or "absent"
    sawEmpty,     \* the namespace controller's last check found nothing left
    seenTerm,     \* the operator saw the namespace terminating
    drained,      \* the operator saw the record closed with nothing pending
    listedEmpty,  \* the operator's last listing through the binding found nothing
    released,     \* the operator put the release of the binding on record
    fAtRelease,   \* fenced objects in the namespace when the release was put on record
    absent,       \* the operator declared the environment absent
    label,        \* the namespace's label: "env" (the environment's) or "cleanup"
    recreated,    \* the operator created the gone namespace again
    sys,          \* a system write in the recreated namespace: "none", one of Admitting, "pending",
                  \* "stored", "done" or "orphan"
    sys1,         \* a system write in the first incarnation: "none", "pending", "stored", "done" or "orphan"
    late,         \* a write naming no owner, by a user neither fenced nor a system creator, in the
                  \* namespace created again: as sys
    nsAdmitted,   \* CREATEs of the namespace again admitted so far
    nsPending,    \* CREATEs of the namespace again admitted and not ended
    releasedHere, \* the release on record is of the namespace as it is now, not of one gone before
    recVer,       \* the record's version, as far as the CREATEs of the namespace again write it
    proof,        \* a proof pass read the namespaces and found the environment absent
    proofVer,     \* the record's version when that pass first read it
    stale,        \* admission still sees the namespace as it was before it was created again
    staleLabel,   \* the label of that namespace, the one gone before, as the cache shows it: "env",
                  \* "cleanup" or "none"
    lateRefused   \* the cleanup admission refused the late writer's CREATE at least once on its
                  \* read of the namespace, while the cache showed no cleanup label (a witness)

writers == <<fAdmitted, fPending, uAdmitted, uPending>>
content == <<fObjects, uObjects, fOrphans, uOrphans>>
operator == <<seenTerm, drained, listedEmpty, released, fAtRelease, absent>>
nsv == <<label, recreated, sys, sys1, late, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>
vars == <<phase, closed, writers, content, binding, sawEmpty, operator, nsv>>

Init ==
    /\ phase = "active" /\ closed = FALSE
    /\ fAdmitted = 0 /\ fPending = 0 /\ uAdmitted = 0 /\ uPending = 0
    /\ fObjects = 0 /\ uObjects = 0 /\ fOrphans = 0 /\ uOrphans = 0
    /\ binding = (IF LateHold THEN "pending" ELSE "held") /\ sawEmpty = FALSE
    /\ label = "env" /\ recreated = FALSE /\ sys = "none" /\ sys1 = "none" /\ late = "none" /\ nsAdmitted = 0 /\ nsPending = 0
    /\ releasedHere = FALSE /\ recVer = 0 /\ proof = FALSE /\ proofVer = 0 /\ stale = FALSE
    /\ staleLabel = "env" /\ lateRefused = FALSE
    /\ seenTerm = FALSE /\ drained = FALSE /\ listedEmpty = FALSE /\ released = FALSE
    /\ fAtRelease = 0 /\ absent = FALSE

\* An unfenced object that names its root by UID is collected once the root is gone,
\* and the root is gone with the namespace.
Left(n) == IF UnfencedOwned THEN 0 ELSE n

\* What a registration or a policy reads from the cache: the namespace gone before, with the
\* label of the namespace gone just before, while the cache is stale (#1322: a write in admission
\* across two recreations does not see the first incarnation again).
CachedLabel == IF stale THEN staleLabel ELSE label

(* Writers. A write is admitted only while the namespace is active (the       *)
(* namespace lifecycle admission); a fenced one also needs the record open.    *)
(* An admitted write is stored or fails at any later time.                     *)
AdmitFenced ==
    /\ phase = "active" /\ label = "env" /\ ~closed /\ fAdmitted < MaxFenced
    /\ fAdmitted' = fAdmitted + 1 /\ fPending' = fPending + 1
    /\ UNCHANGED <<phase, closed, uAdmitted, uPending, content, binding, sawEmpty, operator>>

StoreFenced ==
    /\ fPending > 0 /\ fPending' = fPending - 1
    /\ IF phase = "gone"
         THEN fOrphans' = fOrphans + 1 /\ UNCHANGED fObjects
         ELSE fObjects' = fObjects + 1 /\ UNCHANGED fOrphans
    /\ UNCHANGED <<phase, closed, fAdmitted, uAdmitted, uPending, uObjects, uOrphans,
                   binding, sawEmpty, operator>>

FailFenced ==
    /\ fPending > 0 /\ fPending' = fPending - 1
    /\ UNCHANGED <<phase, closed, fAdmitted, uAdmitted, uPending, content, binding, sawEmpty, operator>>

AdmitUnfenced ==
    \* The workload controllers' writes are refused in a namespace marked for cleanup as the
    \* cache sees it: a stale cache lets them in, and their owner by UID gets them collected.
    /\ phase = "active" /\ CachedLabel = "env" /\ uAdmitted < MaxUnfenced
    /\ uAdmitted' = uAdmitted + 1 /\ uPending' = uPending + 1
    /\ UNCHANGED <<phase, closed, fAdmitted, fPending, content, binding, sawEmpty, operator>>

StoreUnfenced ==
    /\ uPending > 0 /\ uPending' = uPending - 1
    /\ IF phase = "gone"
         THEN uOrphans' = uOrphans + Left(1) /\ UNCHANGED uObjects
         ELSE uObjects' = uObjects + 1 /\ UNCHANGED uOrphans
    /\ UNCHANGED <<phase, closed, fAdmitted, fPending, uAdmitted, fObjects, fOrphans,
                   binding, sawEmpty, operator>>

(* The tenant controller closes the record and deletes the namespace, in       *)
(* either order.                                                               *)
Close ==
    /\ ~closed /\ closed' = TRUE
    /\ UNCHANGED <<phase, writers, content, binding, sawEmpty, operator>>

DeleteNamespace ==
    /\ phase = "active" /\ phase' = "terminating"
    /\ UNCHANGED <<closed, writers, content, binding, sawEmpty, operator>>

(* The namespace controller: it deletes the content, the binding included      *)
(* unless its finalizer holds it; it finalizes the namespace after a check     *)
(* that found nothing, and whatever was stored after that check is left in     *)
(* etcd with no namespace.                                                     *)
DeleteContent ==
    /\ phase = "terminating"
    /\ fObjects' = 0 /\ uObjects' = 0
    /\ binding' = IF binding = "released" \/ (binding = "held" /\ ~CheckHold) THEN "absent" ELSE binding
    /\ UNCHANGED <<phase, closed, writers, fOrphans, uOrphans, sawEmpty, operator>>

CheckEmpty ==
    /\ phase = "terminating"
    /\ sawEmpty' = (fObjects = 0 /\ uObjects = 0 /\ binding \in {"absent", "pending"})
    /\ UNCHANGED <<phase, closed, writers, content, binding, operator>>

Finalize ==
    /\ phase = "terminating" /\ sawEmpty
    /\ phase' = "gone"
    /\ fOrphans' = fOrphans + fObjects /\ uOrphans' = uOrphans + Left(uObjects)
    /\ fObjects' = 0 /\ uObjects' = 0
    \* A hold stored after the last check stays behind, with its finalizer or released.
    /\ binding' = IF binding \in {"held", "released"} THEN "orphan" ELSE binding
    /\ UNCHANGED <<closed, writers, sawEmpty, operator>>

(* The operator. The listing goes through the binding: without it the list is  *)
(* refused and tells nothing.                                                  *)
SeeTerminating ==
    /\ phase = "terminating" /\ ~seenTerm /\ seenTerm' = TRUE
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, drained, listedEmpty, released, fAtRelease, absent>>

\* The hold's own CREATE is a barrier write: on record until it ends, like any other.
SeeDrained ==
    /\ seenTerm /\ ~drained /\ closed /\ fPending = 0 /\ binding # "pending"
    /\ CheckRecreateOnRecord => nsPending = 0
    /\ CheckSystemFenced => sys1 # "pending"
    /\ drained' = TRUE
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, seenTerm, listedEmpty, released, fAtRelease, absent>>

List ==
    /\ phase = "terminating" /\ seenTerm /\ (drained \/ ~CheckDrain) /\ binding = "held"
    /\ listedEmpty' = (fObjects = 0 /\ uObjects = 0)
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, seenTerm, drained, released, fAtRelease, absent>>

MarkRelease ==
    /\ phase = "terminating" /\ ~released /\ binding = "held" /\ seenTerm /\ (drained \/ ~CheckDrain) /\ (listedEmpty \/ ~CheckList)
    /\ released' = TRUE /\ fAtRelease' = fObjects
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, seenTerm, drained, listedEmpty, absent>>

\* The release names the namespace's UID.
MarkReleaseHere == MarkRelease /\ releasedHere' = TRUE /\ UNCHANGED <<label, recreated, sys, sys1, late, nsAdmitted, nsPending, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

RemoveFinalizer ==
    \* An update in a gone namespace is refused: only a terminating one's hold is released.
    \* In a namespace created again after the release, it is released without a new listing.
    /\ phase = "terminating" /\ released /\ binding = "held" /\ binding' = "released"
    /\ UNCHANGED <<phase, closed, writers, content, sawEmpty, operator>>

\* A released hold is proof once the namespace controller deleted it: one it has not deleted
\* was stored after its last check, and may be left behind when it finalizes (#1202).
\* The environment is marked deleted on the record as the proof found it: a CREATE of the
\* namespace again on record keeps it from draining, and so from being marked (#1236).
\* A pass reads the record, then each namespace, then the record again, and marks the
\* environment deleted on condition of the version it read last. Reading the namespaces is a
\* step of its own: a CREATE can be admitted and stored after it.
TakeProof ==
    /\ ~absent /\ ~proof
    /\ CheckRecreateOnRecord => nsPending = 0
    \* A namespace that exists counts only if the release on record is its own: one created
    \* again after the release proves nothing until it is gone.
    /\ \/ released /\ binding = "absent" /\ (phase = "gone" \/ releasedHere)
       \/ phase = "gone" /\ ~CheckHold
    /\ proof' = TRUE /\ proofVer' = recVer
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator,
                   label, recreated, sys, sys1, late, nsAdmitted, nsPending, releasedHere, recVer, stale, staleLabel, lateRefused>>

\* The record read again: drained, and, with CheckProofStable, at the version first read.
DeclareAbsent ==
    /\ proof /\ ~absent
    /\ CheckRecreateOnRecord => nsPending = 0
    /\ CheckProofStable => recVer = proofVer
    /\ absent' = TRUE
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, seenTerm, drained, listedEmpty, released, fAtRelease, nsv>>

\* ... or the record changed, and the pass proves nothing: the next one reads again.
DropProof ==
    /\ proof /\ ~absent
    /\ (~(CheckRecreateOnRecord => nsPending = 0) \/ (CheckProofStable /\ recVer # proofVer))
    /\ proof' = FALSE
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator,
                   label, recreated, sys, sys1, late, nsAdmitted, nsPending, releasedHere, recVer, proofVer, stale, staleLabel, lateRefused>>

\* The hold's own CREATE, admitted while the namespace existed, is stored: in the namespace,
\* or, once the namespace is gone, as an orphan that keeps its finalizer for good (#1202).
StoreHold ==
    /\ binding = "pending"
    /\ binding' = IF phase = "gone" THEN "orphan" ELSE "held"
    /\ UNCHANGED <<phase, closed, writers, content, sawEmpty, operator, nsv>>

\* The operator creates the gone namespace again. The cleanup admission reads the record: it
\* admits the CREATE only while the environment is not deleted (and, with CheckRecreateClosed,
\* closed and drained). On record, the admission puts the CREATE as a pending attempt in the
\* same update, so the record is not drained until the CREATE ends. Off record, it only reads,
\* and two passes can each have a CREATE admitted (#1236).
AdmitRecreate ==
    \* A pass marks the cleanup on record while the hold is left under the name, and may send
    \* its CREATE at any later time: once marked, the name stays marked.
    /\ CanRecreate /\ ~absent /\ phase = "gone" /\ (binding = "orphan" \/ nsAdmitted > 0) /\ nsAdmitted < MaxRecreate
    /\ CheckRecreateClosed => (closed /\ fPending = 0 /\ (CheckRecreateOnRecord => nsPending = 0)
                                /\ (CheckSystemFenced => sys1 # "pending"))
    /\ nsAdmitted' = nsAdmitted + 1 /\ nsPending' = nsPending + 1
    /\ recVer' = IF CheckRecreateOnRecord THEN recVer + 1 ELSE recVer
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, sys1, late, releasedHere, proof, proofVer, stale, staleLabel, lateRefused>>

\* An admitted CREATE is stored at any later time. Stored while the name is free, what was left
\* under it, the orphaned hold included, is in the namespace again, and the namespace
\* controller can delete it; while the namespace exists, it is refused.
StoreRecreate ==
    /\ nsPending > 0 /\ nsPending' = nsPending - 1
    /\ IF phase = "gone"
         THEN /\ phase' = "active" /\ label' = RecreateLabel /\ recreated' = TRUE
              /\ binding' = IF binding = "orphan" THEN "held" ELSE binding
              /\ fObjects' = fOrphans /\ uObjects' = uOrphans /\ fOrphans' = 0 /\ uOrphans' = 0
              \* A system object left under the name is in the namespace again, and goes with it.
              /\ sys1' = IF sys1 = "orphan" THEN "stored" ELSE sys1
              /\ sys' = IF sys = "orphan" THEN "stored" ELSE sys
              /\ late' = IF late = "orphan" THEN "stored" ELSE late
              /\ seenTerm' = FALSE /\ listedEmpty' = FALSE /\ sawEmpty' = FALSE
              /\ releasedHere' = FALSE
              \* The API server's cache may not have seen the namespace created again yet.
              /\ stale' \in {FALSE, StaleAdmission}
              \* What the cache can still show is the namespace gone just before, with its label:
              \* after a second recreation, the one created again for cleanup. With
              \* StaleUnlabeled, it can show the environment's namespace with neither label, as a
              \* namespace with only the delivery label, or none, would be. One created for
              \* cleanup carries its label from its CREATE, and the cache never shows it without.
              /\ staleLabel' \in IF StaleUnlabeled /\ label # "cleanup" THEN {label, "none"} ELSE {label}
              /\ UNCHANGED <<closed, writers, drained, released, fAtRelease, absent, nsAdmitted, lateRefused>>
         ELSE UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, sys1, late, nsAdmitted, releasedHere, stale, staleLabel, lateRefused>>
    \* Its end is resolved on the record.
    /\ recVer' = IF CheckRecreateOnRecord THEN recVer + 1 ELSE recVer
    /\ UNCHANGED <<proof, proofVer>>

\* Failures are finite: the last CREATE the bound admits is not refused, or a bound reached
\* by failures alone would read as a proof that never ends.
FailRecreate ==
    /\ nsPending > 0 /\ nsPending' = nsPending - 1
    /\ ~(nsAdmitted = MaxRecreate /\ nsPending = 1)
    /\ recVer' = IF CheckRecreateOnRecord THEN recVer + 1 ELSE recVer
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, sys1, late, nsAdmitted, releasedHere, proof, proofVer, stale, staleLabel, lateRefused>>

\* ... and deletes it, while the environment is not deleted: no pass runs for a deleted one.
DeleteRecreated == recreated /\ ~absent /\ DeleteNamespace /\ UNCHANGED nsv

\* The service account controller and the root CA publisher create in every new namespace,
\* and their objects name no owner. The exclusion admits them in a namespace with the
\* environment's label; nothing is created in one marked for cleanup. Like any admitted
\* write, theirs can be stored after the namespace is gone.
\* Premises of this abstraction. sys stands for their write in the namespace created again for
\* cleanup, sys1 for one in the first incarnation; each namespace gets one of each kind, so one
\* write stands for them. A system object stored in the namespace ("stored") is deleted by the
\* namespace controller's next pass over the content ("done"); one still there when the namespace
\* is finalized, or stored after it is gone, stays ("orphan"). CheckEmpty and List do not see sys or sys1: the
\* proof must not need them to, and NoObjectAfterAbsent checks them directly. A fenced write
\* ends on the record when it ends (StoreSystem1 is fair): one whose webhook fails after it
\* put it on record never ends, and that is #1246.
\*
\* A CREATE in the namespace created again, by a system creator (sys) or by anyone else (late),
\* passes admission in steps, and the API server's namespace cache can catch up between any two
\* (#1298, #1322):
\*   - arriving, while the namespace is active (the namespace lifecycle admission): the
\*     exclusion, on its own read of the cache, refuses everyone but the fenced writers and the
\*     system creators in a namespace it sees with the environment's label. The barrier fences
\*     a system creator's write there on its live read of the namespace (#1235). The two
\*     evaluations are one step, and that loses no behavior: between them only the cache can
\*     catch up (CatchUp) and the namespace can start terminating, the two commute, and the
\*     later steps may still take place after either.
\*   - "checking": the cleanup admission's first registration chooses the write on its own read
\*     of the cache (CleanupSelection). Chosen, the admission reads the namespace and refuses
\*     the write if it carries the cleanup label or cannot be read (CheckSystemLive), or if the
\*     cache shows the label (~CheckSystemLive).
\*   - "second": with CleanupSelection "labels", the registration of the environment's label,
\*     on its own read of the cache.
\* A refused write goes back to "none": the writer may try again. One that no step refuses is
\* "pending", and is stored at any later time.
Admitting == {"checking", "second"}


\* The cleanup admission's decision on a write it is sent, reading the namespace from the API
\* server (live) or from the cache.
CleanupRefuses(live) ==
    IF live THEN phase = "gone" \/ label = "cleanup" ELSE CachedLabel = "cleanup"

\* The cleanup admission's first registration sends it the write.
FirstSent ==
    IF CleanupSelection = "name" THEN TRUE ELSE CachedLabel = "cleanup"

\* One step of the cleanup admission for a write in state x, from "checking" or "second".
CleanupStep(x, live) ==
    IF x = "checking"
      THEN IF FirstSent
             THEN IF CleanupRefuses(live) THEN "none" ELSE "pending"
             ELSE IF CleanupSelection = "labels" THEN "second" ELSE "pending"
      ELSE IF CachedLabel = "env"
             THEN IF CleanupRefuses(live) THEN "none" ELSE "pending"
             ELSE "pending"

\* The exclusion admits a system creator. The barrier reads the namespace live: it fences the
\* write only where the label is there.
AdmitSystem ==
    /\ recreated /\ phase = "active" /\ sys = "none"
    /\ ~(label = "env" /\ CheckSystemFencedAgain /\ closed) /\ sys' = "checking"
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys1, late, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

CheckSystem ==
    /\ sys \in {"checking", "second"} /\ sys' = CleanupStep(sys, CheckSystemLive)
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys1, late, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

\* Stored in the namespace, the namespace controller deletes it; stored after, it stays.
StoreSystem ==
    /\ sys = "pending" /\ sys' = IF phase = "gone" THEN "orphan" ELSE "stored"
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys1, late, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

\* In the first incarnation, a system write fenced by the barrier needs the record open and is
\* pending on it until it ends, so the drain waits for it (SeeDrained); unfenced, it is on no
\* record and nothing waits for it (#1235).
AdmitSystem1 ==
    /\ ~recreated /\ phase = "active" /\ label = "env" /\ sys1 = "none" /\ sys1' = "pending"
    /\ CheckSystemFenced => ~closed
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, late, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

StoreSystem1 ==
    /\ sys1 = "pending" /\ sys1' = IF phase = "gone" THEN "orphan" ELSE "stored"
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, late, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

\* The namespace controller deletes the system objects with the rest of the content, and
\* finalizing leaves behind the ones still there.
Collected(x) == IF x = "stored" THEN "done" ELSE x
Left1(x) == IF x = "stored" THEN "orphan" ELSE x
DeleteContentNs ==
    /\ DeleteContent /\ sys' = Collected(sys) /\ sys1' = Collected(sys1) /\ late' = Collected(late)
    /\ UNCHANGED <<label, recreated, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>
FinalizeNs ==
    /\ Finalize /\ sys' = Left1(sys) /\ sys1' = Left1(sys1) /\ late' = Left1(late)
    /\ UNCHANGED <<label, recreated, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

\* Anyone else's CREATE in the namespace created again. Every user the exclusion lets in where
\* it sees the environment's label is modeled already, as a fenced writer or a system creator;
\* this one is refused there, and otherwise meets the cleanup admission.
AdmitLate ==
    /\ recreated /\ phase = "active" /\ late = "none" /\ CachedLabel # "env" /\ late' = "checking"
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, sys1, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

CheckLate ==
    /\ late \in {"checking", "second"} /\ late' = CleanupStep(late, CheckLateLive)
    \* Only a refusal the cache could not have made, of the namespace read with its cleanup
    \* label, is the read's: a namespace gone is refused without a label to read.
    /\ lateRefused' = (lateRefused \/ (late' = "none" /\ phase # "gone" /\ label = "cleanup" /\ CachedLabel # "cleanup"))
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, sys1, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel>>

StoreLate ==
    /\ late = "pending" /\ late' = IF phase = "gone" THEN "orphan" ELSE "stored"
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, sys1, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, stale, staleLabel, lateRefused>>

\* The cache catches up with the namespace as it is.
CatchUp ==
    /\ stale /\ stale' = FALSE
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, operator, label, recreated, sys, sys1, late, nsAdmitted, nsPending, releasedHere, recVer, proof, proofVer, staleLabel, lateRefused>>

Kept(A) == A /\ UNCHANGED nsv

Next ==
    \/ Kept(AdmitFenced) \/ Kept(StoreFenced) \/ Kept(FailFenced) \/ Kept(AdmitUnfenced) \/ Kept(StoreUnfenced)
    \/ Kept(Close) \/ Kept(DeleteNamespace) \/ DeleteContentNs \/ Kept(CheckEmpty) \/ FinalizeNs
    \/ Kept(SeeTerminating) \/ Kept(SeeDrained) \/ Kept(List) \/ MarkReleaseHere \/ Kept(RemoveFinalizer)
    \/ TakeProof \/ DeclareAbsent \/ DropProof
    \/ StoreHold \/ AdmitRecreate \/ StoreRecreate \/ FailRecreate \/ DeleteRecreated
    \/ AdmitSystem \/ CheckSystem \/ StoreSystem
    \/ AdmitSystem1 \/ StoreSystem1 \/ AdmitLate \/ CheckLate \/ StoreLate \/ CatchUp

Fairness ==
    /\ WF_vars(Kept(StoreFenced) \/ Kept(FailFenced)) /\ WF_vars(Kept(StoreUnfenced))
    /\ WF_vars(DeleteContentNs) /\ WF_vars(Kept(CheckEmpty)) /\ WF_vars(FinalizeNs)
    /\ WF_vars(Kept(SeeTerminating)) /\ WF_vars(Kept(SeeDrained)) /\ WF_vars(Kept(List))
    /\ WF_vars(MarkReleaseHere) /\ WF_vars(Kept(RemoveFinalizer)) /\ WF_vars(TakeProof) /\ WF_vars(DeclareAbsent) /\ WF_vars(DropProof)
    /\ WF_vars(StoreHold) /\ WF_vars(AdmitRecreate) /\ WF_vars(StoreRecreate \/ FailRecreate)
    /\ WF_vars(DeleteRecreated) /\ WF_vars(CheckSystem) /\ WF_vars(StoreSystem) /\ WF_vars(StoreSystem1)
    /\ WF_vars(CheckLate) /\ WF_vars(StoreLate) /\ WF_vars(CatchUp)

Spec == Init /\ [][Next]_vars /\ Fairness

TypeOK ==
    /\ phase \in {"active", "terminating", "gone"}
    /\ binding \in {"pending", "held", "released", "absent", "orphan"}
    /\ label \in {"env", "cleanup"}
    /\ sys \in {"none", "pending", "stored", "done", "orphan"} \cup Admitting
    /\ sys1 \in {"none", "pending", "stored", "done", "orphan"}
    /\ late \in {"none", "pending", "stored", "done", "orphan"} \cup Admitting
    /\ staleLabel \in {"env", "cleanup", "none"} /\ lateRefused \in BOOLEAN
    /\ fPending <= fAdmitted /\ fAdmitted <= MaxFenced
    /\ uPending <= uAdmitted /\ uAdmitted <= MaxUnfenced
    /\ nsPending <= nsAdmitted /\ nsAdmitted <= MaxRecreate

\* Once the environment is declared absent, nothing of it is left in etcd, then or
\* later: absent stays TRUE, so an orphan stored after the declaration violates it.
NoObjectAfterAbsent == absent => (fOrphans = 0 /\ uOrphans = 0 /\ sys # "orphan" /\ sys1 # "orphan" /\ late # "orphan" /\ binding # "orphan")

\* Not a property of the protocol: a check that the cleanup admission, on its read of the
\* namespace, refuses a write of a user neither fenced nor a system creator in the namespace
\* created again, so the configurations that hold do not hold because none ever gets there
\* (#1322).
LateNeverRefused == ~lateRefused

\* Nothing creates the namespace again once the environment is deleted: no pass would delete
\* it (#1236).
NoNamespaceAfterAbsent == absent => phase # "active"

\* The listing is what shows the namespace held nothing fenced when the release went on
\* record: the drain and the hold alone keep orphans out, and leave the namespace controller
\* to delete what is still there.
NothingFencedAtRelease == released => fAtRelease = 0

\* The hold does not keep the namespace forever: once it is deleted and the record
\* closed, it is gone.
Finalized == (phase = "terminating" /\ closed) ~> (phase = "gone")

\* A closed environment whose namespace is deleted ends: its absence is declared.
Ends == (closed /\ phase # "active") ~> absent
=============================================================================
