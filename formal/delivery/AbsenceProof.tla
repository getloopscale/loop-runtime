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
    CheckList       \* the operator releases only after its listing found nothing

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
    absent        \* the operator declared the environment absent

writers == <<fAdmitted, fPending, uAdmitted, uPending>>
content == <<fObjects, uObjects, fOrphans, uOrphans>>
operator == <<seenTerm, drained, listedEmpty, released, fAtRelease, absent>>
vars == <<phase, closed, writers, content, binding, sawEmpty, operator>>

Init ==
    /\ phase = "active" /\ closed = FALSE
    /\ fAdmitted = 0 /\ fPending = 0 /\ uAdmitted = 0 /\ uPending = 0
    /\ fObjects = 0 /\ uObjects = 0 /\ fOrphans = 0 /\ uOrphans = 0
    /\ binding = "held" /\ sawEmpty = FALSE
    /\ seenTerm = FALSE /\ drained = FALSE /\ listedEmpty = FALSE /\ released = FALSE
    /\ fAtRelease = 0 /\ absent = FALSE

\* An unfenced object that names its root by UID is collected once the root is gone,
\* and the root is gone with the namespace.
Left(n) == IF UnfencedOwned THEN 0 ELSE n

(* Writers. A write is admitted only while the namespace is active (the       *)
(* namespace lifecycle admission); a fenced one also needs the record open.    *)
(* An admitted write is stored or fails at any later time.                     *)
AdmitFenced ==
    /\ phase = "active" /\ ~closed /\ fAdmitted < MaxFenced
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
    /\ phase = "active" /\ uAdmitted < MaxUnfenced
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
    /\ sawEmpty' = (fObjects = 0 /\ uObjects = 0 /\ binding = "absent")
    /\ UNCHANGED <<phase, closed, writers, content, binding, operator>>

Finalize ==
    /\ phase = "terminating" /\ sawEmpty
    /\ phase' = "gone"
    /\ fOrphans' = fOrphans + fObjects /\ uOrphans' = uOrphans + Left(uObjects)
    /\ fObjects' = 0 /\ uObjects' = 0
    /\ UNCHANGED <<closed, writers, binding, sawEmpty, operator>>

(* The operator. The listing goes through the binding: without it the list is  *)
(* refused and tells nothing.                                                  *)
SeeTerminating ==
    /\ phase = "terminating" /\ ~seenTerm /\ seenTerm' = TRUE
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, drained, listedEmpty, released, fAtRelease, absent>>

SeeDrained ==
    /\ seenTerm /\ ~drained /\ closed /\ fPending = 0
    /\ drained' = TRUE
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, seenTerm, listedEmpty, released, fAtRelease, absent>>

List ==
    /\ seenTerm /\ (drained \/ ~CheckDrain) /\ binding = "held"
    /\ listedEmpty' = (fObjects = 0 /\ uObjects = 0)
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, seenTerm, drained, released, fAtRelease, absent>>

MarkRelease ==
    /\ ~released /\ binding = "held" /\ seenTerm /\ (drained \/ ~CheckDrain) /\ (listedEmpty \/ ~CheckList)
    /\ released' = TRUE /\ fAtRelease' = fObjects
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, seenTerm, drained, listedEmpty, absent>>

RemoveFinalizer ==
    /\ released /\ binding = "held" /\ binding' = "released"
    /\ UNCHANGED <<phase, closed, writers, content, sawEmpty, operator>>

DeclareAbsent ==
    /\ ~absent
    /\ \/ released /\ binding # "held"
       \/ phase = "gone" /\ ~CheckHold
    /\ absent' = TRUE
    /\ UNCHANGED <<phase, closed, writers, content, binding, sawEmpty, seenTerm, drained, listedEmpty, released, fAtRelease>>

Next ==
    \/ AdmitFenced \/ StoreFenced \/ FailFenced \/ AdmitUnfenced \/ StoreUnfenced
    \/ Close \/ DeleteNamespace \/ DeleteContent \/ CheckEmpty \/ Finalize
    \/ SeeTerminating \/ SeeDrained \/ List \/ MarkRelease \/ RemoveFinalizer \/ DeclareAbsent

\* Writes end, the namespace controller and the operator keep running; the tenant
\* controller is not forced to delete anything.
Fairness ==
    /\ WF_vars(StoreFenced \/ FailFenced) /\ WF_vars(StoreUnfenced)
    /\ WF_vars(DeleteContent) /\ WF_vars(CheckEmpty) /\ WF_vars(Finalize)
    /\ WF_vars(SeeTerminating) /\ WF_vars(SeeDrained) /\ WF_vars(List)
    /\ WF_vars(MarkRelease) /\ WF_vars(RemoveFinalizer)

Spec == Init /\ [][Next]_vars /\ Fairness

TypeOK ==
    /\ phase \in {"active", "terminating", "gone"}
    /\ binding \in {"held", "released", "absent"}
    /\ fPending <= fAdmitted /\ fAdmitted <= MaxFenced
    /\ uPending <= uAdmitted /\ uAdmitted <= MaxUnfenced

\* Once the environment is declared absent, nothing of it is left in etcd, then or
\* later: absent stays TRUE, so an orphan stored after the declaration violates it.
NoObjectAfterAbsent == absent => (fOrphans = 0 /\ uOrphans = 0)

\* The listing is what shows the namespace held nothing fenced when the release went on
\* record: the drain and the hold alone keep orphans out, and leave the namespace controller
\* to delete what is still there.
NothingFencedAtRelease == released => fAtRelease = 0

\* The hold does not keep the namespace forever: once it is deleted and the record
\* closed, it is gone.
Finalized == (phase = "terminating" /\ closed) ~> (phase = "gone")
=============================================================================
