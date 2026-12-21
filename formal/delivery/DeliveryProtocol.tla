--------------------------- MODULE DeliveryProtocol ---------------------------
(***************************************************************************)
(* Delivery of one customer environment from the control plane (API and    *)
(* Postgres) to cells (#1062).                                             *)
(*                                                                         *)
(* The API records delivery revisions and commands. A pull agent in each   *)
(* cell writes the EnvironmentRelease (CR). A cell-local operator applies  *)
(* the revision's child objects, reports health with a sequence number,   *)
(* prunes, and runs the deletion finalizer. Old operator leaders can still *)
(* execute writes they decided before losing leadership.                  *)
(*                                                                         *)
(* Failure model:                                                          *)
(* - every command ever issued stays deliverable, so an agent can write    *)
(*   any old command at any time, more than once, in any order (replay,    *)
(*   delay, lost acknowledgement, crash and retry);                        *)
(* - every status report ever emitted can reach the API at any time, more  *)
(*   than once, in any order;                                              *)
(* - a stale operator leader can create or delete a child object late;    *)
(* - any actor can stop taking steps at any time (outage); the cell's     *)
(*   state and the API's rows are what survives a crash.                  *)
(*                                                                         *)
(* Each Check* constant switches one guard. The safe models set all of     *)
(* them; each mutant model clears one and must produce a counterexample.  *)
(* Not modeled: Postgres restore (phase 8 of #1062) and payload contents.  *)
(*                                                                         *)
(* Run every model with formal/delivery/check.sh.                          *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    Cells,                \* cells the environment can be placed in
    Objs,                 \* names of child objects
    MaxRev,               \* bound on delivery revisions
    MaxEpoch,             \* bound on placement epochs (cell moves)
    MaxFlaps,             \* bound on health losses per cell
    MaxStaleOps,          \* bound on stale leader writes in flight at once
    CheckRevision,        \* cell admission refuses a spec write that is not newer
    CheckTomb,            \* a deletion leaves a tomb that refuses older spec writes
    CheckChildTomb,       \* the tomb also refuses child writes of older revisions
    CheckObservedGen,     \* a status names the revision the operator applied
    CheckStatusSeq,       \* the API accepts only a status newer than the last one
    CheckCurrentRev,      \* activation requires the status of the desired revision
    CheckStamp,           \* applying a revision stamps every child it keeps
    CheckChildPrecondition, \* a prune DELETE carries the version it decided on
    CheckPrepareFirst     \* a cell move retires the origin only after the destination is active

\* Objects each revision needs: even revisions drop object "b", so revision 3
\* needs again what revision 2 pruned.
Need(r) == IF r % 2 = 0 THEN Objs \ {"b"} ELSE Objs

Newer(a, b) == a.epoch > b.epoch \/ (a.epoch = b.epoch /\ a.rev > b.rev)
KeyOf(x) == [epoch |-> x.epoch, rev |-> x.rev]
NoKey == [epoch |-> 0, rev |-> 0]
MaxKey(a, b) == IF Newer(a, b) THEN a ELSE b

VARIABLES
    desired,     \* API: [rev, epoch, cell, deleting, gone]
    toRetire,    \* API: cells left by a move whose retirement is not yet commanded
    pending,     \* API: commanded deletions not yet confirmed, [cell, epoch, rev]
    active,      \* API: serving revision [rev, epoch, cell]; rev = 0 means none
    cancelled,   \* API: revisions cancelled before they became active
    lastStatus,  \* API: last accepted status per cell
    sent,        \* API: every command ever issued
    acked,       \* API: newest key a cell is confirmed to hold, read back from it
    cr,          \* cell: the EnvironmentRelease
    tomb,        \* cell: newest deletion key (kept in CellEnvironment)
    objs,        \* cell: child objects, name -> [exists, stamp]
    ops,         \* cell: writes a stale operator leader decided and may still run
    seqCtr,      \* cell: status sequence counter
    flaps,       \* cell: health losses so far
    statusMsgs,  \* every status report ever emitted
    everReady,   \* ghost: <<cell, epoch, rev>> really ready at some moment
    recvLatest,  \* ghost: the newest-sequence status the API has received per cell
    maxSeen      \* ghost: newest key ever written to the spec in each cell

vars == <<desired, toRetire, pending, active, cancelled, lastStatus, sent, acked,
          cr, tomb, objs, ops, seqCtr, flaps, statusMsgs, everReady, recvLatest, maxSeen>>

apiVars == <<desired, toRetire, pending, active, cancelled, lastStatus, sent, acked>>
cellVars == <<cr, tomb, objs, ops, seqCtr, flaps>>
ghostVars == <<everReady, recvLatest, maxSeen>>

NoCR == [exists |-> FALSE, epoch |-> 0, rev |-> 0, deleting |-> FALSE,
         applied |-> NoKey, ready |-> FALSE]
NoObj == [exists |-> FALSE, stamp |-> 0]
NoStatus == [cell |-> "none", epoch |-> 0, rev |-> 0, seq |-> 0, ready |-> FALSE,
             deleted |-> FALSE]

Cmd(kind, c, k) == [kind |-> kind, cell |-> c, epoch |-> k.epoch, rev |-> k.rev]
DesiredKey == KeyOf(desired)

Init ==
    /\ \E c \in Cells :
         /\ desired = [rev |-> 1, epoch |-> 1, cell |-> c, deleting |-> FALSE, gone |-> FALSE]
         /\ sent = {Cmd("apply", c, [epoch |-> 1, rev |-> 1])}
    /\ toRetire = {}
    /\ pending = {}
    /\ active = [rev |-> 0, epoch |-> 0, cell |-> desired.cell]
    /\ cancelled = {}
    /\ lastStatus = [c \in Cells |-> NoStatus]
    /\ acked = [c \in Cells |-> NoKey]
    /\ cr = [c \in Cells |-> NoCR]
    /\ tomb = [c \in Cells |-> NoKey]
    /\ objs = [c \in Cells |-> [o \in Objs |-> NoObj]]
    /\ ops = {}
    /\ seqCtr = [c \in Cells |-> 0]
    /\ flaps = [c \in Cells |-> 0]
    /\ statusMsgs = {}
    /\ everReady = {}
    /\ recvLatest = [c \in Cells |-> NoStatus]
    /\ maxSeen = [c \in Cells |-> NoKey]

-----------------------------------------------------------------------------
(* API actions. Each runs in one Postgres transaction, under the environment *)
(* lock.                                                                   *)

Deploy ==
    /\ ~desired.deleting /\ desired.rev < MaxRev
    /\ desired' = [desired EXCEPT !.rev = @ + 1]
    /\ sent' = sent \cup {Cmd("apply", desired.cell, KeyOf(desired'))}
    /\ UNCHANGED <<toRetire, pending, active, cancelled, lastStatus, acked>>
    /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs>> /\ UNCHANGED ghostVars

\* Cancel the current operation before it activates. The compensation is a
\* new revision; the cancelled one can never activate afterwards.
Cancel ==
    /\ ~desired.deleting /\ desired.rev < MaxRev
    /\ active.rev # desired.rev
    /\ desired' = [desired EXCEPT !.rev = @ + 1]
    /\ cancelled' = cancelled \cup {desired.rev}
    /\ sent' = sent \cup {Cmd("apply", desired.cell, KeyOf(desired'))}
    /\ UNCHANGED <<toRetire, pending, active, lastStatus, acked>>
    /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs>> /\ UNCHANGED ghostVars

\* Move the environment to another cell. With CheckPrepareFirst the origin keeps
\* serving and is retired only after the destination activates.
Move ==
    /\ ~desired.deleting /\ desired.rev < MaxRev /\ desired.epoch < MaxEpoch
    /\ \E c \in Cells \ {desired.cell} :
         LET d == [desired EXCEPT !.rev = @ + 1, !.epoch = @ + 1, !.cell = c]
             k == KeyOf(d)
         IN /\ desired' = d
            /\ IF CheckPrepareFirst
               THEN /\ toRetire' = (toRetire \ {c}) \cup {desired.cell}
                    /\ pending' = {p \in pending : p.cell # c}
                    /\ sent' = sent \cup {Cmd("apply", c, k)}
               ELSE /\ toRetire' = toRetire \ {c}
                    /\ pending' = {p \in pending : p.cell # c} \cup
                                  {[cell |-> desired.cell, epoch |-> k.epoch, rev |-> k.rev]}
                    /\ sent' = sent \cup {Cmd("apply", c, k), Cmd("delete", desired.cell, k)}
    /\ UNCHANGED <<active, cancelled, lastStatus, acked>>
    /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs>> /\ UNCHANGED ghostVars

\* Retire a cell the environment left, once the destination serves.
Retire ==
    /\ ~desired.deleting
    /\ active.rev # 0 /\ active.cell = desired.cell /\ active.epoch = desired.epoch
    /\ \E c \in toRetire :
         /\ toRetire' = toRetire \ {c}
         /\ pending' = pending \cup {[cell |-> c, epoch |-> desired.epoch, rev |-> desired.rev]}
         /\ sent' = sent \cup {Cmd("delete", c, DesiredKey)}
    /\ UNCHANGED <<desired, active, cancelled, lastStatus, acked>>
    /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs>> /\ UNCHANGED ghostVars

Delete ==
    /\ ~desired.deleting /\ desired.rev < MaxRev
    /\ LET d == [desired EXCEPT !.rev = @ + 1, !.deleting = TRUE]
           k == KeyOf(d)
           cs == {p.cell : p \in pending} \cup toRetire \cup {desired.cell}
       IN /\ desired' = d
          /\ toRetire' = {}
          /\ pending' = {[cell |-> c, epoch |-> k.epoch, rev |-> k.rev] : c \in cs}
          /\ sent' = sent \cup {Cmd("delete", c, k) : c \in cs}
    /\ UNCHANGED <<active, cancelled, lastStatus, acked>>
    /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs>> /\ UNCHANGED ghostVars

\* A health report reaches the API. With CheckStatusSeq an older one is dropped.
Receive ==
    \E m \in statusMsgs :
       /\ ~m.deleted
       /\ (CheckStatusSeq => m.seq > lastStatus[m.cell].seq)
       /\ lastStatus' = [lastStatus EXCEPT ![m.cell] = m]
       /\ recvLatest' = [recvLatest EXCEPT ![m.cell] =
                           IF m.seq > @.seq THEN m ELSE @]
       /\ UNCHANGED <<desired, toRetire, pending, active, cancelled, sent, acked>>
       /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs, everReady, maxSeen>>

\* Conditional activation from the last accepted status of the desired cell.
Activate ==
    LET c == desired.cell
        m == lastStatus[c]
    IN /\ ~desired.deleting
       /\ m.ready /\ m.cell = c
       /\ (CheckCurrentRev => (m.epoch = desired.epoch /\ m.rev = desired.rev))
       /\ m.rev > active.rev
       /\ active' = [rev |-> m.rev, epoch |-> m.epoch, cell |-> c]
       /\ UNCHANGED <<desired, toRetire, pending, cancelled, lastStatus, sent, acked>>
       /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs>> /\ UNCHANGED ghostVars

\* A cell confirmed a deletion at least as new as the one pending for it.
ConfirmDeleted ==
    \E m \in statusMsgs :
       /\ m.deleted
       /\ \E p \in pending : p.cell = m.cell /\ ~Newer(p, m)
       /\ LET rest == {p \in pending : p.cell # m.cell}
              done == desired.deleting /\ rest = {}
          IN /\ pending' = rest
             /\ desired' = [desired EXCEPT !.gone = done]
             /\ active' = IF done THEN [active EXCEPT !.rev = 0] ELSE active
       /\ UNCHANGED <<toRetire, cancelled, lastStatus, sent, acked>>
       /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs>> /\ UNCHANGED ghostVars

\* The API reads back what a cell holds and confirms commands up to it.
CellKey(c) == MaxKey(IF cr[c].exists THEN KeyOf(cr[c]) ELSE NoKey, tomb[c])

Ack(c) ==
    /\ Newer(CellKey(c), acked[c])
    /\ acked' = [acked EXCEPT ![c] = CellKey(c)]
    /\ UNCHANGED <<desired, toRetire, pending, active, cancelled, lastStatus, sent>>
    /\ UNCHANGED cellVars /\ UNCHANGED <<statusMsgs>> /\ UNCHANGED ghostVars

-----------------------------------------------------------------------------
(* Agent in a cell. *)

Admit(c, k) ==
    /\ CheckRevision => (cr[c].exists => Newer(k, cr[c]))
    /\ CheckTomb => Newer(k, tomb[c])

Emit(c, k, ready, deleted) ==
    /\ seqCtr' = [seqCtr EXCEPT ![c] = @ + 1]
    /\ statusMsgs' = statusMsgs \cup
         {[cell |-> c, epoch |-> k.epoch, rev |-> k.rev, seq |-> seqCtr[c] + 1,
           ready |-> ready, deleted |-> deleted]}

WriteCmd(c, cmd) ==
    /\ cmd.cell = c
    /\ Admit(c, KeyOf(cmd))
    /\ ~(cmd.kind = "apply" /\ cr[c].deleting)
    /\ maxSeen' = [maxSeen EXCEPT ![c] = MaxKey(@, KeyOf(cmd))]
    /\ IF cmd.kind = "apply"
       THEN /\ cr' = [cr EXCEPT ![c] =
                        IF @.exists THEN [@ EXCEPT !.epoch = cmd.epoch, !.rev = cmd.rev]
                        ELSE [NoCR EXCEPT !.exists = TRUE, !.epoch = cmd.epoch,
                                          !.rev = cmd.rev]]
            /\ UNCHANGED <<tomb, seqCtr, statusMsgs>>
       ELSE IF cr[c].exists
            THEN /\ cr' = [cr EXCEPT ![c].deleting = TRUE, ![c].epoch = cmd.epoch,
                                     ![c].rev = cmd.rev, ![c].ready = FALSE]
                 /\ UNCHANGED <<tomb, seqCtr, statusMsgs>>
            ELSE \* Nothing to delete here: record the tomb and confirm.
                 /\ tomb' = [tomb EXCEPT ![c] = MaxKey(@, KeyOf(cmd))]
                 /\ Emit(c, KeyOf(cmd), FALSE, TRUE)
                 /\ UNCHANGED cr
    /\ UNCHANGED apiVars /\ UNCHANGED <<objs, ops, flaps, everReady, recvLatest>>

\* Replay: any command ever issued for the cell.
Write(c) == \E cmd \in sent : WriteCmd(c, cmd)

\* Normal progress: the newest command not yet confirmed.
LatestFor(c) == {cmd \in sent : cmd.cell = c /\
                    \A other \in sent : other.cell = c => ~Newer(other, cmd)}
WriteLatest(c) ==
    \E cmd \in LatestFor(c) : Newer(cmd, acked[c]) /\ WriteCmd(c, cmd)

-----------------------------------------------------------------------------
(* Operator in a cell (current leader). *)

AppliedRev(c) == cr[c].applied.rev
ChildAdmitted(c, stamp, k) == CheckChildTomb => Newer(k, tomb[c])

\* Start applying the spec revision: readiness of the previous one is void.
StartApply(c) ==
    /\ cr[c].exists /\ ~cr[c].deleting
    /\ KeyOf(cr[c]) # cr[c].applied
    /\ cr' = [cr EXCEPT ![c].applied = KeyOf(cr[c]), ![c].ready = FALSE]
    /\ IF cr[c].ready THEN Emit(c, cr[c].applied, FALSE, FALSE)
                      ELSE UNCHANGED <<seqCtr, statusMsgs>>
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, ops, flaps>> /\ UNCHANGED ghostVars

\* Write one child the applied revision needs. With CheckStamp an existing
\* child is re-stamped even when its content is unchanged. The write may leave
\* a duplicate behind in a stale leader (stale CREATE).
ApplyChild(c, o, leaveStale) ==
    /\ cr[c].exists /\ ~cr[c].deleting /\ cr[c].applied # NoKey
    /\ o \in Need(AppliedRev(c))
    /\ IF CheckStamp THEN objs[c][o].stamp # AppliedRev(c) ELSE ~objs[c][o].exists
    /\ objs' = [objs EXCEPT ![c][o] = [exists |-> TRUE, stamp |-> AppliedRev(c)]]
    /\ (leaveStale => Cardinality(ops) < MaxStaleOps)
    /\ ops' = IF leaveStale
              THEN ops \cup {[cell |-> c, obj |-> o, kind |-> "create",
                              stamp |-> AppliedRev(c), key |-> cr[c].applied]}
              ELSE ops
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, seqCtr, flaps, statusMsgs>>
    /\ UNCHANGED ghostVars

ChildrenReady(c) ==
    \A o \in Need(AppliedRev(c)) :
        objs[c][o].exists /\ (CheckStamp => objs[c][o].stamp = AppliedRev(c))

\* Every child of the applied revision is healthy.
BecomeReady(c) ==
    /\ cr[c].exists /\ ~cr[c].deleting /\ ~cr[c].ready
    /\ cr[c].applied # NoKey /\ ChildrenReady(c)
    /\ cr' = [cr EXCEPT ![c].ready = TRUE]
    /\ Emit(c, IF CheckObservedGen THEN cr[c].applied ELSE KeyOf(cr[c]), TRUE, FALSE)
    /\ everReady' = everReady \cup {<<c, cr[c].applied.epoch, AppliedRev(c)>>}
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, ops, flaps, recvLatest, maxSeen>>

Degrade(c) ==
    /\ cr[c].exists /\ cr[c].ready /\ flaps[c] < MaxFlaps
    /\ cr' = [cr EXCEPT ![c].ready = FALSE]
    /\ flaps' = [flaps EXCEPT ![c] = @ + 1]
    /\ Emit(c, cr[c].applied, FALSE, FALSE)
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, ops>> /\ UNCHANGED ghostVars

Orphan(c, o) ==
    /\ cr[c].exists /\ ~cr[c].deleting /\ cr[c].ready
    /\ objs[c][o].exists /\ o \notin Need(AppliedRev(c))

\* Prune by the current leader, from a fresh read.
Prune(c, o) ==
    /\ Orphan(c, o)
    /\ objs' = [objs EXCEPT ![c][o] = NoObj]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, ops, seqCtr, flaps, statusMsgs>>
    /\ UNCHANGED ghostVars

\* A leader decides a prune and loses leadership before running it.
StaleDecidePrune(c, o) ==
    /\ Orphan(c, o) /\ Cardinality(ops) < MaxStaleOps
    /\ ops' = ops \cup {[cell |-> c, obj |-> o, kind |-> "delete",
                         stamp |-> objs[c][o].stamp, key |-> cr[c].applied]}
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, objs, seqCtr, flaps, statusMsgs>>
    /\ UNCHANGED ghostVars

\* The stale leader's write lands late.
RunStaleOp(op) ==
    LET c == op.cell
        o == op.obj
    IN /\ ops' = ops \ {op}
       /\ IF op.kind = "delete"
          THEN objs' = IF objs[c][o].exists /\
                          (CheckChildPrecondition => objs[c][o].stamp = op.stamp)
                       THEN [objs EXCEPT ![c][o] = NoObj]
                       ELSE objs
          ELSE objs' = IF ~objs[c][o].exists /\ ChildAdmitted(c, op.stamp, op.key)
                       THEN [objs EXCEPT ![c][o] = [exists |-> TRUE, stamp |-> op.stamp]]
                       ELSE objs
       /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, seqCtr, flaps, statusMsgs>>
       /\ UNCHANGED ghostVars

\* Deletion finalizer, in separate steps: tomb first, then children, then the CR.
DeletionKey(c) == KeyOf(cr[c])

WriteTomb(c) ==
    /\ cr[c].exists /\ cr[c].deleting /\ Newer(DeletionKey(c), tomb[c])
    /\ tomb' = [tomb EXCEPT ![c] = DeletionKey(c)]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, objs, ops, seqCtr, flaps, statusMsgs>>
    /\ UNCHANGED ghostVars

TombWritten(c) == ~Newer(DeletionKey(c), tomb[c])

DeleteChild(c, o) ==
    /\ cr[c].exists /\ cr[c].deleting /\ TombWritten(c)
    /\ objs[c][o].exists
    /\ objs' = [objs EXCEPT ![c][o] = NoObj]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, ops, seqCtr, flaps, statusMsgs>>
    /\ UNCHANGED ghostVars

RemoveCR(c) ==
    /\ cr[c].exists /\ cr[c].deleting /\ TombWritten(c)
    /\ \A o \in Objs : ~objs[c][o].exists
    /\ cr' = [cr EXCEPT ![c] = NoCR]
    /\ Emit(c, DeletionKey(c), FALSE, TRUE)
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, ops, flaps>> /\ UNCHANGED ghostVars

-----------------------------------------------------------------------------
CellStep(c) ==
    \/ WriteLatest(c) \/ Ack(c) \/ StartApply(c) \/ BecomeReady(c)
    \/ WriteTomb(c) \/ RemoveCR(c)
    \/ \E o \in Objs : ApplyChild(c, o, FALSE) \/ Prune(c, o) \/ DeleteChild(c, o)

Next ==
    \/ Deploy \/ Cancel \/ Move \/ Retire \/ Delete
    \/ Receive \/ Activate \/ ConfirmDeleted
    \/ \E c \in Cells :
         \/ CellStep(c) \/ Write(c) \/ Degrade(c)
         \/ \E o \in Objs : ApplyChild(c, o, TRUE) \/ StaleDecidePrune(c, o)
    \/ \E op \in ops : RunStaleOp(op)

Spec == Init /\ [][Next]_vars

Symmetry == Permutations(Cells)

-----------------------------------------------------------------------------
(* Safety properties. *)

\* A cell's resource always holds the newest spec ever written there.
NoRegressiveWrite ==
    \A c \in Cells : cr[c].exists => KeyOf(cr[c]) = maxSeen[c]

\* The serving revision was really ready in that cell, at that epoch.
NoFalseActivation ==
    active.rev # 0 => <<active.cell, active.epoch, active.rev>> \in everReady

\* At the moment of activation, the newest report the API has received from
\* that cell says the activated revision is ready (B19).
ActivationOnLatestHealth ==
    [][(active'.rev # 0 /\ active'.rev # active.rev) =>
         LET m == recvLatest'[active'.cell]
         IN m.ready /\ m.rev = active'.rev /\ m.epoch = active'.epoch]_vars

\* A cancelled revision never becomes the serving one.
CancelledNeverActive == active.rev \notin cancelled

\* The serving pointer only moves forward while the environment exists.
ActivationMonotonic == [][active'.rev >= active.rev \/ desired'.gone]_vars

\* The cell that serves keeps its resource until the API moves the pointer (B22).
ServingCellIntact ==
    (active.rev # 0 /\ ~desired.deleting) =>
        cr[active.cell].exists /\ ~cr[active.cell].deleting

\* A child the ready revision needs is never removed under it (B14).
NoLiveChildDeleted ==
    [][\A c \in Cells : \A o \in Objs :
         (cr[c].exists /\ ~cr[c].deleting /\ cr[c].ready /\ cr'[c] = cr[c]
          /\ o \in Need(AppliedRev(c)) /\ objs[c][o].exists)
         => objs'[c][o].exists]_vars

\* Once the environment is gone, nothing of it is left in any cell, and that
\* stays true whatever arrives late.
NoLeftoverAfterDelete ==
    desired.gone =>
        \A c \in Cells : ~cr[c].exists /\ \A o \in Objs : ~objs[c][o].exists

\* The API never confirms a key a cell does not hold.
AckTruthful == \A c \in Cells : ~Newer(acked[c], CellKey(c))

TypeOK ==
    /\ desired.rev \in 1..MaxRev /\ desired.epoch \in 1..MaxEpoch
    /\ active.rev \in 0..MaxRev
    /\ \A c \in Cells : flaps[c] \in 0..MaxFlaps
=============================================================================
