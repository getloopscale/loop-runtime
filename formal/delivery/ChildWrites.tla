----------------------------- MODULE ChildWrites -----------------------------
(***************************************************************************)
(* Child writes of the cell operator for one EnvironmentRelease (#1064).   *)
(*                                                                         *)
(* DeliveryProtocol.tla treats child writes as atomic. This model checks   *)
(* the guards that make that abstraction hold for one child name:         *)
(* - a leader that lost leadership can still run a CREATE, a server-side   *)
(*   apply PATCH or a DELETE it decided earlier, at any later time;        *)
(* - another actor can create an object with the same name (foreign       *)
(*   owner), which the operator must neither adopt, overwrite nor delete; *)
(* - each object incarnation has its own UID, and every write moves its   *)
(*   resourceVersion.                                                     *)
(*                                                                         *)
(* Revisions alternate: odd revisions need the child, even ones do not.   *)
(* Revisions 1 and 3 carry the same content, so the child is unchanged    *)
(* between them; revision 5 changes it. The API settles a revision once   *)
(* it is ready (abstracting activation), and prune waits for that.        *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxRev,                 \* bound on revisions
    MaxStaleOps,            \* bound on stale leader writes in flight at once
    MaxForeign,             \* bound on objects created by another actor
    CheckStamp,             \* every revision re-stamps the child, changed or not
    CheckChildPrecondition, \* PATCH and DELETE carry the UID and resourceVersion read
    CheckChildTomb,         \* admission refuses child writes the deletion tomb covers
    CheckOwner              \* the operator only touches objects it owns

Need(r) == r % 2 = 1
Content(r) == IF r <= 3 THEN 1 ELSE 2
NoObj == [exists |-> FALSE, uid |-> 0, owner |-> "none", stamp |-> 0, content |-> 0, rv |-> 0]

VARIABLES
    rev,       \* spec revision of the EnvironmentRelease
    deleting,  \* the EnvironmentRelease is being deleted
    removed,   \* the finalizer completed and the EnvironmentRelease is gone
    applied,   \* revision the current leader applies
    ready,     \* the current leader certified the applied revision
    keep,      \* revision the API settled
    tomb,      \* deletion tomb: child writes of revisions up to it are refused
    obj,       \* the child object
    nextId,    \* source of UIDs and resourceVersions
    ops,       \* writes a stale leader decided and may still run
    foreign,   \* foreign creations so far
    touched    \* ghost: the operator wrote or deleted a foreign object

vars == <<rev, deleting, removed, applied, ready, keep, tomb, obj, nextId, ops, foreign, touched>>

Init ==
    /\ rev = 1 /\ deleting = FALSE /\ removed = FALSE
    /\ applied = 0 /\ ready = FALSE /\ keep = 0 /\ tomb = 0
    /\ obj = NoObj /\ nextId = 1 /\ ops = {} /\ foreign = 0 /\ touched = FALSE

Mine == obj.exists /\ obj.owner = "env"

\* API: a new revision, or the deletion.
Advance ==
    /\ ~deleting /\ rev < MaxRev
    /\ rev' = rev + 1
    /\ UNCHANGED <<deleting, removed, applied, ready, keep, tomb, obj, nextId, ops, foreign, touched>>

Delete ==
    /\ ~deleting
    /\ deleting' = TRUE /\ ready' = FALSE
    /\ UNCHANGED <<rev, removed, applied, keep, tomb, obj, nextId, ops, foreign, touched>>

\* API: the applied revision is ready and becomes the settled one.
Settle ==
    /\ ~deleting /\ ready /\ applied = rev /\ keep # rev
    /\ keep' = rev
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, tomb, obj, nextId, ops, foreign, touched>>

StartApply ==
    /\ ~deleting /\ applied # rev
    /\ applied' = rev /\ ready' = FALSE
    /\ UNCHANGED <<rev, deleting, removed, keep, tomb, obj, nextId, ops, foreign, touched>>

AddOp(op, leaveStale) ==
    IF leaveStale THEN /\ Cardinality(ops) < MaxStaleOps /\ ops' = ops \cup {op}
                  ELSE UNCHANGED ops

\* The current leader writes the child the applied revision needs. It may also
\* leave the same write behind in a leader that lost leadership.
Create(leaveStale) ==
    /\ ~deleting /\ applied # 0 /\ Need(applied) /\ ~obj.exists
    /\ obj' = [exists |-> TRUE, uid |-> nextId, owner |-> "env", stamp |-> applied,
               content |-> Content(applied), rv |-> nextId]
    /\ nextId' = nextId + 1
    /\ AddOp([kind |-> "create", uid |-> 0, rv |-> 0, stamp |-> applied], leaveStale)
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, tomb, foreign, touched>>

Patch(leaveStale) ==
    /\ ~deleting /\ applied # 0 /\ Need(applied) /\ obj.exists
    /\ CheckOwner => obj.owner = "env"
    /\ IF CheckStamp THEN obj.stamp # applied ELSE obj.content # Content(applied)
    /\ obj' = [obj EXCEPT !.owner = "env", !.stamp = applied, !.content = Content(applied),
                          !.rv = nextId]
    /\ nextId' = nextId + 1
    /\ touched' = (touched \/ obj.owner # "env")
    /\ AddOp([kind |-> "patch", uid |-> obj.uid, rv |-> obj.rv, stamp |-> applied], leaveStale)
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, tomb, foreign>>

\* Without the stamp the operator still compares the content it reads.
ChildReady ==
    Need(applied) =>
        (Mine /\ IF CheckStamp THEN obj.stamp = applied ELSE obj.content = Content(applied))

BecomeReady ==
    /\ ~deleting /\ ~ready /\ applied = rev /\ ChildReady
    /\ ready' = TRUE
    /\ UNCHANGED <<rev, deleting, removed, applied, keep, tomb, obj, nextId, ops, foreign, touched>>

\* Prune once the applied revision, which no longer needs the child, is settled.
Prune(leaveStale) ==
    /\ ~deleting /\ ready /\ ~Need(applied) /\ keep = applied /\ obj.exists
    /\ CheckOwner => obj.owner = "env"
    /\ obj' = NoObj
    /\ touched' = (touched \/ obj.owner # "env")
    /\ AddOp([kind |-> "delete", uid |-> obj.uid, rv |-> obj.rv, stamp |-> 0], leaveStale)
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, tomb, nextId, foreign>>

\* A leader decides the same prune and loses leadership before running it.
DecidePrune ==
    /\ ~deleting /\ ready /\ ~Need(applied) /\ keep = applied /\ obj.exists
    /\ CheckOwner => obj.owner = "env"
    /\ AddOp([kind |-> "delete", uid |-> obj.uid, rv |-> obj.rv, stamp |-> 0], TRUE)
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, tomb, obj, nextId, foreign, touched>>

\* A leader decides the patch the applied revision needs and loses leadership
\* before sending it; the PATCH carries the UID and resourceVersion it read.
DecidePatch ==
    /\ ~deleting /\ applied # 0 /\ Need(applied) /\ obj.exists
    /\ CheckOwner => Mine
    /\ IF CheckStamp THEN obj.stamp # applied ELSE obj.content # Content(applied)
    /\ AddOp([kind |-> "patch", uid |-> obj.uid, rv |-> obj.rv, stamp |-> applied], TRUE)
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, tomb, obj, nextId, foreign, touched>>

\* Deletion finalizer: tomb first, then the child, then the EnvironmentRelease.
WriteTomb ==
    /\ deleting /\ tomb < rev
    /\ tomb' = rev
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, obj, nextId, ops, foreign, touched>>

DeleteChild ==
    /\ deleting /\ tomb = rev /\ obj.exists
    /\ CheckOwner => obj.owner = "env"
    /\ obj' = NoObj
    /\ touched' = (touched \/ obj.owner # "env")
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, tomb, nextId, ops, foreign>>

RemoveCR ==
    /\ deleting /\ tomb = rev /\ ~removed /\ ~Mine
    /\ removed' = TRUE
    /\ UNCHANGED <<rev, deleting, applied, ready, keep, tomb, obj, nextId, ops, foreign, touched>>

\* Another actor creates an object with the child's name.
ForeignCreate ==
    /\ foreign < MaxForeign /\ ~obj.exists
    /\ obj' = [exists |-> TRUE, uid |-> nextId, owner |-> "foreign", stamp |-> 0,
               content |-> 0, rv |-> nextId]
    /\ nextId' = nextId + 1 /\ foreign' = foreign + 1
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, tomb, ops, touched>>

\* A stale leader's write lands late.
Matches(op) == CheckChildPrecondition => (obj.uid = op.uid /\ obj.rv = op.rv)
Admitted(op) == CheckChildTomb => op.stamp > tomb

RunStaleOp(op) ==
    /\ ops' = ops \ {op}
    /\ CASE op.kind = "create" ->
              IF ~obj.exists /\ Admitted(op)
              THEN /\ obj' = [exists |-> TRUE, uid |-> nextId, owner |-> "env",
                              stamp |-> op.stamp, content |-> Content(op.stamp), rv |-> nextId]
                   /\ nextId' = nextId + 1 /\ UNCHANGED touched
              ELSE UNCHANGED <<obj, nextId, touched>>
         [] op.kind = "patch" ->
              IF obj.exists /\ Matches(op) /\ Admitted(op)
              THEN /\ obj' = [obj EXCEPT !.owner = "env", !.stamp = op.stamp,
                                         !.content = Content(op.stamp), !.rv = nextId]
                   /\ nextId' = nextId + 1
                   /\ touched' = (touched \/ obj.owner # "env")
              ELSE UNCHANGED <<obj, nextId, touched>>
         [] OTHER ->
              IF obj.exists /\ Matches(op)
              THEN /\ obj' = NoObj /\ UNCHANGED nextId
                   /\ touched' = (touched \/ obj.owner # "env")
              ELSE UNCHANGED <<obj, nextId, touched>>
    /\ UNCHANGED <<rev, deleting, removed, applied, ready, keep, tomb, foreign>>

Next ==
    \/ Advance \/ Delete \/ Settle \/ StartApply \/ BecomeReady
    \/ WriteTomb \/ DeleteChild \/ RemoveCR \/ ForeignCreate \/ DecidePrune \/ DecidePatch
    \/ Patch(FALSE)
    \/ \E s \in BOOLEAN : Create(s) \/ Prune(s)
    \/ \E op \in ops : RunStaleOp(op)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* The operator never adopts, overwrites or deletes an object it does not own.
NoForeignTouched == ~touched

\* While the applied revision is certified ready, the child it needs is the
\* operator's, with that revision's content.
LiveChildIntact ==
    (ready /\ ~deleting /\ Need(applied)) =>
        (Mine /\ obj.content = Content(applied))

\* The settled revision keeps the child it needs until a newer one settles.
KeptChildIntact ==
    (keep # 0 /\ ~deleting /\ Need(keep)) => Mine

\* Nothing of the operator's is left or created after the finalizer completed.
NoResurrection == removed => ~Mine

TypeOK ==
    /\ rev \in 1..MaxRev /\ applied \in 0..MaxRev /\ keep \in 0..MaxRev /\ tomb \in 0..MaxRev
    /\ obj.owner \in {"none", "env", "foreign"} /\ Cardinality(ops) <= MaxStaleOps
=============================================================================
