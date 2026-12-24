--------------------------- MODULE FieldOwnership ---------------------------
(***************************************************************************)
(* Field ownership of one object the cell operator applies (#1247).        *)
(*                                                                         *)
(* The barrier admits an operator write only under the field manager of    *)
(* its attempt, barrier/<generation>/<attempt>. Server-side apply releases *)
(* the fields an apply omits, and keeps one owner per field across         *)
(* generations, only when one stable manager owns them at rest. So each    *)
(* write of an existing object takes three requests:                       *)
(*   1. an update of managedFields alone, conditional on the               *)
(*      resourceVersion read, that renames the stable entry to the         *)
(*      attempt's;                                                         *)
(*   2. the apply under the attempt's manager, conditional on the          *)
(*      resourceVersion the rename returned;                               *)
(*   3. once the barrier resolved the attempt, a second conditional update *)
(*      of managedFields that renames the entry back to the stable one.    *)
(* A CREATE stores the object under the attempt's manager, then takes      *)
(* step 3. A conflict at any step goes back to the start of the attempt:   *)
(* read again, decide again. After a restart, recovery renames back every  *)
(* entry of an attempt the barrier resolved.                               *)
(*                                                                         *)
(* An update of managedFields replaces the whole list with the one it      *)
(* sends, which is the list the operator read: that is why steps 1 and 3   *)
(* are conditional. Another writer (the HPA, for one) owns the replica     *)
(* count and may write it at any time. ApplyDesign.tla abstracts the three *)
(* requests as the one write of an attempt; this model checks that the     *)
(* abstraction keeps ownership sound, as AckAttempt.tla does for the       *)
(* outbox reply.                                                           *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    NAttempts,      \* attempt identities the barrier hands out
    MaxCrashes,     \* restarts of the operator process
    MaxOther,       \* writes of the replica count by the other writer
    GRenameBack,    \* step 3 is taken after the barrier resolves the attempt
    GRecover,       \* a restart renames back the entries of resolved attempts
    GConditional    \* steps 1 and 3 are conditional on the resourceVersion

Attempts == 1..NAttempts
Revs == {1, 2}
Fields == {"spec", "old", "replicas"}
\* Revision 1 applies spec and old; revision 2 omits old, which must be released.
Desired(r) == IF r = 1 THEN {"spec", "old"} ELSE {"spec"}
\* Managers are numbers: TLC cannot compare a string with a number in one set.
None == 0
Stable == NAttempts + 1
Other == NAttempts + 2
Managers == {Stable, Other, None} \cup Attempts

VARIABLES
    exists,      \* the object is stored
    rv,          \* its resourceVersion
    owner,       \* field -> the manager whose entry holds it
    rec,         \* attempt -> free, open or resolved, in the barrier record
    op,          \* the operator process
    applied,     \* the last revision whose apply was stored
    crashes, others

vars == <<exists, rv, owner, rec, op, applied, crashes, others>>

NoOwner == [f \in Fields |-> None]
Idle == [alive |-> TRUE, mode |-> "idle", a |-> 0, step |-> "none", readRV |-> 0, read |-> NoOwner, rev |-> 0]

Init ==
    /\ exists = FALSE /\ rv = 0 /\ owner = NoOwner
    /\ rec = [a \in Attempts |-> "free"]
    /\ op = Idle /\ applied = 0
    /\ crashes = 0 /\ others = 0

Open == {a \in Attempts : rec[a] = "open"}
Rename(o, from, to) == [f \in Fields |-> IF o[f] = from THEN to ELSE o[f]]
Write == rv' = rv + 1

\* The operator opens an attempt for the next revision and reads the object.
Begin ==
    /\ op.alive /\ op.mode = "idle" /\ applied < 2
    /\ \E a \in Attempts :
         /\ rec[a] = "free"
         /\ rec' = [rec EXCEPT ![a] = "open"]
         /\ op' = [op EXCEPT !.mode = "work", !.a = a, !.step = "read", !.readRV = rv, !.read = owner, !.rev = applied + 1]
    /\ UNCHANGED <<exists, rv, owner, applied, crashes, others>>

\* A conflict goes back to the start of the attempt: read again.
Reread ==
    /\ op.alive /\ op.mode = "work" /\ op.step = "conflict"
    /\ op' = [op EXCEPT !.step = "read", !.readRV = rv, !.read = owner]
    /\ UNCHANGED <<exists, rv, owner, rec, applied, crashes, others>>

\* CREATE of an absent object, under the attempt's manager.
Create ==
    /\ op.alive /\ op.mode = "work" /\ op.step = "read"
    /\ \A f \in Fields : op.read[f] = None
    /\ IF exists
         THEN /\ op' = [op EXCEPT !.step = "conflict"]
              /\ UNCHANGED <<exists, rv, owner, applied>>
         ELSE /\ exists' = TRUE /\ Write
              /\ owner' = [f \in Fields |-> IF f \in Desired(op.rev) THEN op.a ELSE owner[f]]
              /\ applied' = op.rev
              /\ op' = [op EXCEPT !.step = "written", !.readRV = rv + 1]
    /\ UNCHANGED <<rec, crashes, others>>

\* Step 1: rename the stable entry to the attempt's. The request sends the
\* list it read, renamed.
RenameToAttempt ==
    /\ op.alive /\ op.mode = "work" /\ op.step = "read"
    /\ \E f \in Fields : op.read[f] # None
    /\ IF GConditional /\ rv # op.readRV
         THEN /\ op' = [op EXCEPT !.step = "conflict"]
              /\ UNCHANGED <<rv, owner>>
         ELSE /\ owner' = Rename(op.read, Stable, op.a) /\ Write
              /\ op' = [op EXCEPT !.step = "renamed", !.readRV = rv + 1]
    /\ UNCHANGED <<exists, rec, applied, crashes, others>>

\* Step 2: the apply under the attempt's manager, conditional on the
\* resourceVersion step 1 returned. A field the apply names and another
\* manager owns conflicts; a field the attempt owns and the apply omits is
\* released.
Apply ==
    /\ op.alive /\ op.mode = "work" /\ op.step = "renamed"
    /\ IF rv # op.readRV \/ \E f \in Desired(op.rev) : owner[f] \notin {op.a, None}
         THEN /\ op' = [op EXCEPT !.step = "conflict"]
              /\ UNCHANGED <<rv, owner, applied>>
         ELSE /\ owner' = [f \in Fields |->
                             IF f \in Desired(op.rev) THEN op.a
                             ELSE IF owner[f] = op.a THEN None ELSE owner[f]]
              /\ Write /\ applied' = op.rev
              /\ op' = [op EXCEPT !.step = "written", !.readRV = rv + 1]
    /\ UNCHANGED <<exists, rec, crashes, others>>

\* The barrier resolves the attempt once its write is on record.
Resolve ==
    /\ op.alive /\ op.mode = "work" /\ op.step = "written"
    /\ rec' = [rec EXCEPT ![op.a] = "resolved"]
    /\ op' = [op EXCEPT !.step = "resolved", !.read = owner, !.readRV = rv]
    /\ UNCHANGED <<exists, rv, owner, applied, crashes, others>>

\* Step 3: rename the attempt's entry back to the stable one. A conflict
\* reads again and renames again: the attempt is resolved, its write stands.
RenameBack ==
    /\ op.alive /\ op.mode = "work" /\ op.step = "resolved"
    /\ IF ~GRenameBack
         THEN /\ op' = Idle /\ UNCHANGED <<rv, owner>>
         ELSE IF GConditional /\ rv # op.readRV
         THEN /\ op' = [op EXCEPT !.read = owner, !.readRV = rv]
              /\ UNCHANGED <<rv, owner>>
         ELSE /\ owner' = Rename(op.read, op.a, Stable) /\ Write
              /\ op' = Idle
    /\ UNCHANGED <<exists, rec, applied, crashes, others>>

\* The process stops at any point; what it did not store is lost.
Crash ==
    /\ op.alive /\ crashes < MaxCrashes
    /\ op' = [Idle EXCEPT !.alive = FALSE]
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<exists, rv, owner, rec, applied, others>>

\* A new process starts. The barrier decides every attempt left open from its
\* evidence (an open attempt here is resolved: what it stored stands, and a
\* rename alone stored no field value), then recovery runs.
Restart ==
    /\ ~op.alive
    /\ rec' = [a \in Attempts |-> IF rec[a] = "open" THEN "resolved" ELSE rec[a]]
    /\ op' = [Idle EXCEPT !.mode = IF GRecover THEN "recover" ELSE "idle", !.read = owner, !.readRV = rv]
    /\ UNCHANGED <<exists, rv, owner, applied, crashes, others>>

Orphans(o) == {a \in Attempts : rec[a] = "resolved" /\ \E f \in Fields : o[f] = a}

\* Recovery renames back, one conditional update per attempt, every entry of
\* a resolved attempt; a conflict reads again.
Recover ==
    /\ op.alive /\ op.mode = "recover"
    /\ IF Orphans(owner) = {}
         THEN /\ op' = Idle /\ UNCHANGED <<rv, owner>>
         ELSE IF rv # op.readRV
         THEN /\ op' = [op EXCEPT !.read = owner, !.readRV = rv]
              /\ UNCHANGED <<rv, owner>>
         ELSE \E a \in Orphans(op.read) :
                /\ owner' = Rename(op.read, a, Stable) /\ Write
                /\ op' = [op EXCEPT !.read = owner', !.readRV = rv + 1]
    /\ UNCHANGED <<exists, rec, applied, crashes, others>>

\* The other writer applies the replica count under its own manager.
OtherWrite ==
    /\ exists /\ others < MaxOther
    /\ owner' = [owner EXCEPT !["replicas"] = Other] /\ Write
    /\ others' = others + 1
    /\ UNCHANGED <<exists, rec, op, applied, crashes>>

Next ==
    \/ Begin \/ Reread \/ Create \/ RenameToAttempt \/ Apply \/ Resolve \/ RenameBack
    \/ Crash \/ Restart \/ Recover \/ OtherWrite

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
TypeOK ==
    /\ owner \in [Fields -> Managers]
    /\ rec \in [Attempts -> {"free", "open", "resolved"}]

\* Only the attempt in flight, or recovery, leaves an attempt's entry on the
\* object: at rest the operator's fields belong to the stable manager.
NoOrphanEntry ==
    \A f \in Fields : owner[f] \in Attempts =>
        \/ op.alive /\ op.mode = "work" /\ op.a = owner[f]
        \/ op.alive /\ op.mode = "recover"
        \/ ~op.alive

\* The operator never takes or drops the other writer's field.
OtherKept == others > 0 => owner["replicas"] = Other

\* At rest the stable manager owns exactly what the last stored revision
\* applies: a field revision 2 omits is released.
OwnsWhatItApplies ==
    (op.alive /\ op.mode = "idle" /\ applied > 0) =>
        {f \in Fields : owner[f] = Stable} = Desired(applied)

\* Every field the operator applied is held by its stable manager or by an
\* attempt: never lost to no one while the revision still applies it.
NoFieldLost == applied > 0 => \A f \in Desired(applied) : owner[f] # None

=============================================================================
