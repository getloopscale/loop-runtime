--------------------------- MODULE DeliveryProtocol ---------------------------
(***************************************************************************)
(* Delivery of one customer environment from the control plane (API and    *)
(* Postgres) to cells (#1064, phase 1 of #1062).                           *)
(*                                                                         *)
(* The API records delivery revisions, at most one operation in flight per *)
(* environment. A pull agent in each cell writes the EnvironmentRelease    *)
(* (CR) and reports what the cell holds. A cell-local operator applies the *)
(* revision's child objects, reports health with a sequence number, prunes *)
(* only after the API settled the applied revision, and runs the deletion  *)
(* finalizer. An edge publishes the route the API wants.                  *)
(*                                                                         *)
(* Failure model:                                                          *)
(* - every command ever issued stays deliverable: an agent can write any   *)
(*   old command at any time, more than once, in any order;               *)
(* - every health report ever emitted can reach the API at any time, more *)
(*   than once, in any order;                                              *)
(* - read-back reports (what a cell holds, what it deleted) are derived    *)
(*   from durable cell state, can be lost, and are sent again;            *)
(* - any actor can stop between any two steps; a cell in LosableCells can *)
(*   become unreachable for good, after which it takes no step at all;    *)
(* - contents in BrokenSrcs never become healthy.                         *)
(*                                                                         *)
(* Child writes are atomic here. ChildWrites.tla checks the operator's     *)
(* child-level guards against stale leaders, foreign owners and late       *)
(* CREATE, PATCH and DELETE, and gives the guarantee this model assumes:  *)
(* the operator never removes a child the revisions it must keep need,    *)
(* and nothing is created after the deletion tomb covers it.              *)
(*                                                                         *)
(* Each Check* constant switches one guard. The safe models set all of     *)
(* them; each mutant model clears one and must produce a counterexample.  *)
(* Not modeled: time (status age, deadlines as clocks), Postgres restore   *)
(* (phase 8 of #1062) and payload contents beyond the child set.          *)
(*                                                                         *)
(* Run every model with formal/delivery/check.sh.                          *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Cells,                \* cells the environment can be placed in
    Objs,                 \* names of child objects; must contain "b"
    MaxRev,               \* bound on revisions created by deploys and moves
    MaxEpoch,             \* bound on placement epochs (cell moves)
    MaxFlaps,             \* bound on health losses per cell
    LosableCells,         \* cells that may become unreachable for good
    BrokenSrcs,           \* contents that never become healthy
    CheckRevision,        \* cell admission refuses a spec write that is not newer
    CheckTomb,            \* a deletion leaves a tomb that refuses older spec writes
    CheckObservedGen,     \* a status names the revision the operator applied
    CheckStatusSeq,       \* the API accepts only a status newer than the last one
    CheckCurrentRev,      \* activation requires the status of the desired revision
    CheckServingGuard,    \* prune waits until the API settled the applied revision
    CheckCompensation,    \* a cancellation restores the content that was served
    CheckAckReadBack,     \* a command counts as delivered only from a read-back
    CheckPrepareFirst,    \* a move retires the origin only after the destination serves
    CheckRouteConfirmed,  \* ... and after the edge confirmed the new route
    CheckDeleteEveryCell, \* a deletion is commanded to every cell that may hold the environment
    CheckConfirmAllCells, \* the environment is gone only once every cell confirmed its deletion
    CheckRetireAhead,     \* a retire is taken at an epoch above the cell's registration
    CheckRegTomb,         \* core tombstones the registration of every cell of a deletion
    CheckTombBeforeNamespace, \* no namespace is created under a registration's tombstone
    CheckCloseOnTomb      \* the operator closes an environment only on its registration's tombstone

\* A revision is a delivery of a content. Deploys create a new content named after
\* their revision; moves and compensations reuse one; content 0 is empty (the
\* compensation of a first deploy). Even contents drop object "b".
RevLimit == MaxRev + 2
NeedSrc(s) == IF s = 0 THEN {} ELSE IF s % 2 = 0 THEN Objs \ {"b"} ELSE Objs

None == "none"
Newer(a, b) == a.epoch > b.epoch \/ (a.epoch = b.epoch /\ a.rev > b.rev)
KeyOf(x) == [epoch |-> x.epoch, rev |-> x.rev]
NoKey == [epoch |-> 0, rev |-> 0]
MaxKey(a, b) == IF Newer(a, b) THEN a ELSE b

\* Health reports are ordered by CR incarnation, then by sequence.
SNewer(a, b) == a.inc > b.inc \/ (a.inc = b.inc /\ a.seq > b.seq)

VARIABLES
    desired,      \* API: [rev, epoch, cell, deleting, gone]
    src,          \* API: content of each revision
    comp,         \* API: revisions created by a cancellation
    cancelledSrc, \* API: contents whose delivery was cancelled
    settled,      \* API: newest revision with a final outcome [rev, epoch, cell]
    active,       \* API: serving revision [rev, epoch, cell]; rev = 0 means none
    toRetire,     \* API: cells left by a move whose retirement is not yet commanded
    pending,      \* API: commanded deletions not yet confirmed, [cell, epoch, rev]
    lastStatus,   \* API: last accepted health report per cell
    sent,         \* API: every command ever issued
    acked,        \* API: newest key a cell confirmed holding, from a read-back
    routeWant,    \* API: cell the edge must send traffic to
    routeAck,     \* API: route the edge confirmed, from a read-back
    cr,           \* cell: the EnvironmentRelease
    tomb,         \* cell: newest deletion key (CellEnvironment status)
    nsState,      \* cell: the environment's namespace and registry: None, Live, Closed, Gone
    regEpoch,     \* cell: epoch the environment's registration authorizes, 0 for none
    regTomb,      \* cell: key of the registration's tombstone, NoKey for none (core writes it)
    objs,         \* cell: child object -> revision that last wrote it, 0 if absent
    flaps,        \* cell: health losses so far
    down,         \* cell: unreachable for good
    ackMsg,       \* read-back report of the key a cell holds, in flight
    delMsg,       \* read-back report of a completed deletion, in flight
    statusMsgs,   \* every health report ever emitted
    edge,         \* edge: cell it sends traffic to
    everReady,    \* ghost: <<cell, epoch, rev>> really ready at some moment
    recvLatest,   \* ghost: newest health report the API received per cell
    maxSeen,      \* ghost: newest key ever written to the spec in each cell
    lastActive,   \* ghost: last revision the API activated in each cell
    markedOver    \* ghost: key the release held when a retire marked it for deletion

vars == <<desired, src, comp, cancelledSrc, settled, active, toRetire, pending,
          lastStatus, sent, acked, routeWant, routeAck, cr, tomb, nsState, regEpoch, regTomb, objs, flaps, down,
          ackMsg, delMsg, statusMsgs, edge, everReady, recvLatest, maxSeen, lastActive, markedOver>>

intentVars == <<desired, src, comp, cancelledSrc, settled, active, toRetire, pending, sent>>
apiVars == <<intentVars, lastStatus, acked, routeWant, routeAck>>
cellVars == <<cr, tomb, nsState, regEpoch, regTomb, objs, flaps, down>>
msgVars == <<ackMsg, delMsg, statusMsgs>>
ghostVars == <<everReady, recvLatest, maxSeen, lastActive, markedOver>>

NoCR == [exists |-> FALSE, epoch |-> 0, rev |-> 0, deleting |-> FALSE,
         applied |-> NoKey, ready |-> FALSE, keep |-> 0, inc |-> 0, seq |-> 0]
NoStatus == [cell |-> None, inc |-> 0, seq |-> 0, epoch |-> 0, rev |-> 0, ready |-> FALSE]
NoActive == [rev |-> 0, epoch |-> 0, cell |-> None]

Cmd(kind, c, k) == [kind |-> kind, cell |-> c, epoch |-> k.epoch, rev |-> k.rev]
DesiredKey == KeyOf(desired)
NeedRev(r) == NeedSrc(src[r])
Up(c) == ~down[c]
Idle == settled.rev = desired.rev

Init ==
    /\ \E c \in Cells :
         /\ desired = [rev |-> 1, epoch |-> 1, cell |-> c, deleting |-> FALSE, gone |-> FALSE]
         /\ sent = {Cmd("apply", c, [epoch |-> 1, rev |-> 1])}
    /\ src = [r \in 1..RevLimit |-> IF r = 1 THEN 1 ELSE 0]
    /\ comp = {}
    /\ cancelledSrc = {}
    /\ settled = NoActive
    /\ active = NoActive
    /\ toRetire = {}
    /\ pending = {}
    /\ lastStatus = [c \in Cells |-> NoStatus]
    /\ acked = [c \in Cells |-> NoKey]
    /\ routeWant = None
    /\ routeAck = None
    /\ cr = [c \in Cells |-> NoCR]
    /\ tomb = [c \in Cells |-> NoKey]
    /\ nsState = [c \in Cells |-> IF c = desired.cell THEN "Live" ELSE "None"]
    /\ regEpoch = [c \in Cells |-> IF c = desired.cell THEN 1 ELSE 0]
    /\ regTomb = [c \in Cells |-> NoKey]
    /\ objs = [c \in Cells |-> [o \in Objs |-> 0]]
    /\ flaps = [c \in Cells |-> 0]
    /\ down = [c \in Cells |-> FALSE]
    /\ ackMsg = [c \in Cells |-> NoKey]
    /\ delMsg = [c \in Cells |-> NoKey]
    /\ statusMsgs = {}
    /\ edge = None
    /\ everReady = {}
    /\ recvLatest = [c \in Cells |-> NoStatus]
    /\ maxSeen = [c \in Cells |-> NoKey]
    /\ lastActive = [c \in Cells |-> 0]
    /\ markedOver = [c \in Cells |-> NoKey]

-----------------------------------------------------------------------------
(* API actions. Each runs in one Postgres transaction, under the environment *)
(* lock. A new operation starts only when the previous one settled (B24).    *)

Deploy ==
    /\ ~desired.deleting /\ Idle /\ desired.rev < MaxRev
    /\ LET r == desired.rev + 1
       IN /\ desired' = [desired EXCEPT !.rev = r]
          /\ src' = [src EXCEPT ![r] = r]
          /\ sent' = sent \cup {Cmd("apply", desired.cell, [epoch |-> desired.epoch, rev |-> r])}
    /\ UNCHANGED <<comp, cancelledSrc, settled, active, toRetire, pending>>
    /\ UNCHANGED <<lastStatus, acked, routeWant, routeAck>>
    /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* Cancel the operation in flight, by request or when its deadline passes. The
\* compensation is a new revision with the content that was served, or the empty
\* content when nothing was. A compensation cannot itself be cancelled; a move
\* cannot be cancelled (it completes or the environment is deleted).
CommitCancel ==
    /\ ~desired.deleting /\ ~Idle /\ desired.rev \notin comp
    /\ active.rev = 0 \/ active.cell = desired.cell
    /\ LET r == desired.rev + 1
           s == IF ~CheckCompensation THEN src[desired.rev]
                ELSE IF active.rev = 0 THEN 0 ELSE src[active.rev]
       IN /\ desired' = [desired EXCEPT !.rev = r]
          /\ src' = [src EXCEPT ![r] = s]
          /\ comp' = comp \cup {r}
          /\ cancelledSrc' = cancelledSrc \cup {src[desired.rev]}
          /\ sent' = sent \cup {Cmd("apply", desired.cell, [epoch |-> desired.epoch, rev |-> r])}
    /\ UNCHANGED <<settled, active, toRetire, pending>>
    /\ UNCHANGED <<lastStatus, acked, routeWant, routeAck>>
    /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* A cancellation request names the revision of the operation it cancels. The
\* result is the compensation already created for it (positive), a late request
\* that changes nothing (0), or a request that cancels now (-1). A repeated or
\* late request never creates a second compensation.
CancelResult(r) ==
    IF r + 1 \in comp THEN r + 1
    ELSE IF r = desired.rev /\ ~Idle /\ ~desired.deleting /\ r \notin comp
            /\ (active.rev = 0 \/ active.cell = desired.cell)
         THEN -1
         ELSE 0

CancelRequest(r) == IF CancelResult(r) = -1 THEN CommitCancel ELSE UNCHANGED vars

Cancel == \E r \in 1..desired.rev : CancelRequest(r)

\* Move the served content to another cell. With CheckPrepareFirst the origin
\* keeps serving and is retired only later (Retire).
Move ==
    /\ ~desired.deleting /\ Idle /\ active.rev # 0
    /\ desired.rev < MaxRev /\ desired.epoch < MaxEpoch
    \* One transfer at a time: the previous retirement completed and the edge
    \* confirmed the route to the serving cell.
    /\ toRetire = {} /\ pending = {} /\ routeAck = active.cell
    /\ \E c \in Cells \ {desired.cell} :
         LET r == desired.rev + 1
             k == [epoch |-> desired.epoch + 1, rev |-> r]
         IN /\ desired' = [desired EXCEPT !.rev = r, !.epoch = k.epoch, !.cell = c]
            /\ src' = [src EXCEPT ![r] = src[active.rev]]
            /\ IF CheckPrepareFirst
               THEN /\ toRetire' = (toRetire \ {c}) \cup {desired.cell}
                    /\ pending' = {p \in pending : p.cell # c}
                    /\ sent' = sent \cup {Cmd("apply", c, k)}
               ELSE /\ toRetire' = toRetire \ {c}
                    /\ pending' = {p \in pending : p.cell # c} \cup
                                  {[cell |-> desired.cell, epoch |-> k.epoch, rev |-> k.rev]}
                    /\ sent' = sent \cup {Cmd("apply", c, k), Cmd("delete", desired.cell, k)}
    /\ UNCHANGED <<comp, cancelledSrc, settled, active>>
    /\ UNCHANGED <<lastStatus, acked, routeWant, routeAck>>
    /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* Retire a cell the environment left, once the destination serves and the edge
\* confirmed the route to it.
Retire ==
    /\ ~desired.deleting
    /\ active.rev # 0 /\ active.cell = desired.cell /\ active.epoch = desired.epoch
    /\ CheckRouteConfirmed => (routeAck = desired.cell /\ edge = desired.cell)
    /\ \E c \in toRetire :
         /\ toRetire' = toRetire \ {c}
         /\ pending' = pending \cup {[cell |-> c, epoch |-> desired.epoch, rev |-> desired.rev]}
         /\ sent' = sent \cup {Cmd("delete", c, DesiredKey)}
    /\ UNCHANGED <<desired, src, comp, cancelledSrc, settled, active>>
    /\ UNCHANGED <<lastStatus, acked, routeWant, routeAck>>
    /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge /\ UNCHANGED ghostVars

Delete ==
    /\ ~desired.deleting
    /\ LET r == desired.rev + 1
           k == [epoch |-> desired.epoch, rev |-> r]
           cs == IF CheckDeleteEveryCell
                 THEN {cmd.cell : cmd \in sent} \cup {desired.cell}
                 ELSE {desired.cell}
       IN /\ desired' = [desired EXCEPT !.rev = r, !.deleting = TRUE]
          /\ toRetire' = {}
          /\ pending' = {[cell |-> c, epoch |-> k.epoch, rev |-> k.rev] : c \in cs}
          /\ sent' = sent \cup {Cmd("delete", c, k) : c \in cs}
    /\ routeWant' = None
    /\ UNCHANGED <<src, comp, cancelledSrc, settled, active>>
    /\ UNCHANGED <<lastStatus, acked, routeAck>>
    /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* A health report reaches the API. With CheckStatusSeq an older one is dropped,
\* and so is every report that can no longer be accepted (this only removes
\* steps the guard refuses, so it changes no behavior and keeps the state space
\* small); without the guard every report stays deliverable.
Receive ==
    \E m \in statusMsgs :
       /\ CheckStatusSeq => SNewer(m, lastStatus[m.cell])
       /\ lastStatus' = [lastStatus EXCEPT ![m.cell] = m]
       /\ recvLatest' = [recvLatest EXCEPT ![m.cell] = IF SNewer(m, @) THEN m ELSE @]
       /\ statusMsgs' = IF CheckStatusSeq
                        THEN {x \in statusMsgs : x.cell # m.cell \/ SNewer(x, m)}
                        ELSE statusMsgs
       /\ UNCHANGED intentVars /\ UNCHANGED <<acked, routeWant, routeAck>>
       /\ UNCHANGED cellVars /\ UNCHANGED <<ackMsg, delMsg>> /\ UNCHANGED edge
       /\ UNCHANGED <<everReady, maxSeen, lastActive, markedOver>>

\* Conditional activation from the last accepted report of the desired cell.
Activate ==
    LET c == desired.cell
        m == lastStatus[c]
    IN /\ ~desired.deleting /\ ~Idle /\ src[desired.rev] # 0
       /\ m.ready /\ m.cell = c
       /\ CheckCurrentRev => (m.epoch = desired.epoch /\ m.rev = desired.rev)
       /\ m.rev > active.rev
       /\ active' = [rev |-> m.rev, epoch |-> m.epoch, cell |-> c]
       /\ settled' = active'
       /\ routeWant' = c
       /\ lastActive' = [lastActive EXCEPT ![c] = m.rev]
       /\ UNCHANGED <<desired, src, comp, cancelledSrc, toRetire, pending, sent>>
       /\ UNCHANGED <<lastStatus, acked, routeAck>>
       /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge
       /\ UNCHANGED <<everReady, recvLatest, maxSeen, markedOver>>

\* The empty compensation of a first deploy settles without activating anything.
SettleEmpty ==
    LET c == desired.cell
        m == lastStatus[c]
    IN /\ ~desired.deleting /\ ~Idle /\ src[desired.rev] = 0
       /\ m.ready /\ m.cell = c /\ m.epoch = desired.epoch /\ m.rev = desired.rev
       /\ settled' = [rev |-> desired.rev, epoch |-> desired.epoch, cell |-> c]
       /\ UNCHANGED <<desired, src, comp, cancelledSrc, active, toRetire, pending, sent>>
       /\ UNCHANGED <<lastStatus, acked, routeWant, routeAck>>
       /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* A deletion report reaches the API. It confirms a pending deletion at least as
\* old as the report; any other report is dropped.
ConfirmDeleted(c) ==
    /\ delMsg[c] # NoKey
    /\ delMsg' = [delMsg EXCEPT ![c] = NoKey]
    /\ IF \E p \in pending : p.cell = c /\ ~Newer(p, delMsg[c])
       THEN LET rest == {p \in pending : p.cell # c}
                done == desired.deleting /\ (rest = {} \/ ~CheckConfirmAllCells)
            IN /\ pending' = rest
               /\ desired' = [desired EXCEPT !.gone = done]
               /\ active' = IF done THEN NoActive ELSE active
       ELSE UNCHANGED <<pending, desired, active>>
    /\ UNCHANGED <<src, comp, cancelledSrc, settled, toRetire, sent>>
    /\ UNCHANGED <<lastStatus, acked, routeWant, routeAck>>
    /\ UNCHANGED cellVars /\ UNCHANGED <<ackMsg, statusMsgs>> /\ UNCHANGED edge
    /\ UNCHANGED ghostVars

\* A read-back of what a cell holds reaches the API.
RecvAck(c) ==
    /\ ackMsg[c] # NoKey
    /\ acked' = [acked EXCEPT ![c] = MaxKey(@, ackMsg[c])]
    /\ ackMsg' = [ackMsg EXCEPT ![c] = NoKey]
    /\ UNCHANGED intentVars /\ UNCHANGED <<lastStatus, routeWant, routeAck>>
    /\ UNCHANGED cellVars /\ UNCHANGED <<delMsg, statusMsgs>> /\ UNCHANGED edge
    /\ UNCHANGED ghostVars

\* Mutant only: the API marks the newest command delivered when the agent pulls
\* it, and the agent dies before writing it.
LatestFor(c) == {cmd \in sent : cmd.cell = c /\
                    \A other \in sent : other.cell = c => ~Newer(other, cmd)}
PrematureAck(c) ==
    /\ ~CheckAckReadBack
    /\ \E cmd \in LatestFor(c) :
         /\ Newer(cmd, acked[c])
         /\ acked' = [acked EXCEPT ![c] = KeyOf(cmd)]
    /\ UNCHANGED intentVars /\ UNCHANGED <<lastStatus, routeWant, routeAck>>
    /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* The API reads back the route the edge serves.
ReadRoute ==
    /\ routeAck # edge
    /\ routeAck' = edge
    /\ UNCHANGED intentVars /\ UNCHANGED <<lastStatus, acked, routeWant>>
    /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* The edge publishes the route the API wants. Partial publication is a delay.
PublishRoute ==
    /\ edge # routeWant
    /\ edge' = routeWant
    /\ UNCHANGED apiVars /\ UNCHANGED cellVars /\ UNCHANGED msgVars /\ UNCHANGED ghostVars

-----------------------------------------------------------------------------
(* Agent in a cell. *)

\* An apply is held to the newest key by CheckRevision. A retire is held to it too, as the
\* agent does (TestAgentNeverRetiresBelowTheRetirementUnderWay), with no mutant: a retire
\* below the key a release holds needed the deletion's retire to mark the release first,
\* and with the registration's tombstone the agent writes nothing for it. A move's retire
\* reaches a cell once per transfer, and the cell's tomb refuses it once the transfer ended.
\* The deletion's commands are the ones at the deletion's revision (in the outbox, the
\* commands of the revision of kind 'delete').
IsDeletionKey(k) == desired.deleting /\ k.rev = desired.rev

Admit(c, k, kind) ==
    /\ (kind = "apply" => CheckRevision) =>
         (cr[c].exists => Newer(k, KeyOf(cr[c])))
    /\ CheckTomb => Newer(k, tomb[c])
    \* An apply the registration's tombstone covers is refused.
    /\ kind = "apply" => Newer(k, regTomb[c])
    /\ regEpoch[c] # 0
    \* An apply is for the epoch the registration authorizes. A retire is also taken above
    \* it: the tenant controller registers only the cell that serves, so the cell a move
    \* left keeps the registration of its old epoch, and the move's retire and the
    \* deletion's retire carry the newer one.
    /\ IF kind # "apply" /\ CheckRetireAhead THEN k.epoch >= regEpoch[c]
       ELSE k.epoch = regEpoch[c]

WriteCmd(c, cmd) ==
    /\ Up(c) /\ cmd.cell = c
    \* With the registration's tombstone the agent writes nothing for the deletion's retire: the
    \* operator retires the environment on the tombstone, and the agent only reports it.
    /\ ~(CheckRegTomb /\ cmd.kind # "apply" /\ IsDeletionKey(KeyOf(cmd)))
    \* A closed registry admits no write: the write barrier refuses it.
    /\ nsState[c] = "Live"
    /\ Admit(c, KeyOf(cmd), cmd.kind)
    /\ ~(cmd.kind = "apply" /\ cr[c].exists /\ cr[c].deleting)
    /\ maxSeen' = [maxSeen EXCEPT ![c] = MaxKey(@, KeyOf(cmd))]
    /\ IF cmd.kind = "apply"
       THEN /\ cr' = [cr EXCEPT ![c] =
                        IF @.exists THEN [@ EXCEPT !.epoch = cmd.epoch, !.rev = cmd.rev]
                        ELSE [NoCR EXCEPT !.exists = TRUE, !.epoch = cmd.epoch,
                                          !.rev = cmd.rev, !.inc = cmd.epoch]]
            /\ UNCHANGED <<tomb, markedOver>>
       \* A retire marks the release at its key; markedOver keeps the key the release held,
       \* which RetireCoversHeld compares with the mark.
       ELSE IF cr[c].exists
            THEN /\ cr' = [cr EXCEPT ![c].deleting = TRUE, ![c].epoch = cmd.epoch,
                                     ![c].rev = cmd.rev, ![c].ready = FALSE]
                 /\ markedOver' = [markedOver EXCEPT ![c] = KeyOf(cr[c])]
                 /\ UNCHANGED tomb
            ELSE \* Nothing to delete here: record the tomb.
                 /\ tomb' = [tomb EXCEPT ![c] = MaxKey(@, KeyOf(cmd))]
                 /\ UNCHANGED <<cr, markedOver>>
    /\ UNCHANGED apiVars /\ UNCHANGED <<objs, flaps, down, nsState, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED <<everReady, recvLatest, lastActive>>

\* Replay: any command ever issued for the cell.
Write(c) == \E cmd \in sent : WriteCmd(c, cmd)

\* Normal progress: the newest command not yet confirmed.
WriteLatest(c) ==
    \E cmd \in LatestFor(c) : Newer(cmd, acked[c]) /\ WriteCmd(c, cmd)

\* What the cell holds: its spec key, or the tomb once the resource is gone.
CellKey(c) == MaxKey(IF cr[c].exists THEN KeyOf(cr[c]) ELSE NoKey, tomb[c])

\* Read back what the cell holds and report it.
ReportHeld(c) ==
    /\ Up(c) /\ Newer(CellKey(c), acked[c]) /\ ackMsg[c] # CellKey(c)
    /\ ackMsg' = [ackMsg EXCEPT ![c] = CellKey(c)]
    /\ UNCHANGED apiVars /\ UNCHANGED cellVars /\ UNCHANGED <<delMsg, statusMsgs>>
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* Read back a completed deletion from durable state and report it. A crash
\* between the finalizer and this step loses nothing. The environment's deletion is
\* reported only once the cell's deletion took the namespace.
ReportDeleted(c) ==
    /\ Up(c) /\ ~cr[c].exists /\ tomb[c] # NoKey /\ \A o \in Objs : objs[c][o] = 0
    /\ desired.deleting => nsState[c] \in {"Gone", "None"}
    /\ delMsg[c] # tomb[c]
    /\ delMsg' = [delMsg EXCEPT ![c] = tomb[c]]
    /\ UNCHANGED apiVars /\ UNCHANGED cellVars /\ UNCHANGED <<ackMsg, statusMsgs>>
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* The settled revision of this incarnation reaches the cell.
LearnSettled(c) ==
    /\ Up(c) /\ cr[c].exists /\ ~cr[c].deleting
    /\ settled.cell = c /\ settled.epoch = cr[c].inc /\ settled.rev > cr[c].keep
    /\ cr' = [cr EXCEPT ![c].keep = settled.rev]
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, flaps, down, nsState, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

LoseAck(c) ==
    /\ ackMsg[c] # NoKey
    /\ ackMsg' = [ackMsg EXCEPT ![c] = NoKey]
    /\ UNCHANGED apiVars /\ UNCHANGED cellVars /\ UNCHANGED <<delMsg, statusMsgs>>
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

LoseDel(c) ==
    /\ delMsg[c] # NoKey
    /\ delMsg' = [delMsg EXCEPT ![c] = NoKey]
    /\ UNCHANGED apiVars /\ UNCHANGED cellVars /\ UNCHANGED <<ackMsg, statusMsgs>>
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

LoseCell(c) ==
    /\ c \in LosableCells /\ ~down[c]
    /\ down' = [down EXCEPT ![c] = TRUE]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, objs, flaps, nsState, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

-----------------------------------------------------------------------------
(* Operator in a cell. *)

AppliedRev(c) == cr[c].applied.rev
Msg(c, k, ready) == [cell |-> c, inc |-> cr[c].inc, seq |-> cr[c].seq + 1,
                     epoch |-> k.epoch, rev |-> k.rev, ready |-> ready]

\* Start applying the spec revision: readiness of the previous one is void.
StartApply(c) ==
    /\ Up(c) /\ cr[c].exists /\ ~cr[c].deleting
    /\ KeyOf(cr[c]) # cr[c].applied
    /\ IF cr[c].ready
       THEN /\ cr' = [cr EXCEPT ![c].applied = KeyOf(cr[c]), ![c].ready = FALSE,
                                ![c].seq = @ + 1]
            /\ statusMsgs' = statusMsgs \cup {Msg(c, cr[c].applied, FALSE)}
       ELSE /\ cr' = [cr EXCEPT ![c].applied = KeyOf(cr[c])]
            /\ UNCHANGED statusMsgs
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, flaps, down, nsState, regEpoch, regTomb>>
    /\ UNCHANGED <<ackMsg, delMsg>> /\ UNCHANGED edge /\ UNCHANGED ghostVars

ApplyChild(c, o) ==
    /\ Up(c) /\ cr[c].exists /\ ~cr[c].deleting /\ cr[c].applied # NoKey
    /\ o \in NeedRev(AppliedRev(c)) /\ objs[c][o] # AppliedRev(c)
    /\ objs' = [objs EXCEPT ![c][o] = AppliedRev(c)]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, flaps, down, nsState, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* The applied revision is an empty compensation: it is done when no child is left.
EmptyApply(c) == AppliedRev(c) # 0 /\ src[AppliedRev(c)] = 0
NoChildren(c) == \A o \in Objs : objs[c][o] = 0

ChildrenReady(c) == \A o \in NeedRev(AppliedRev(c)) : objs[c][o] = AppliedRev(c)

\* Every child of the applied revision is healthy, unless its content is broken.
BecomeReady(c) ==
    /\ Up(c) /\ cr[c].exists /\ ~cr[c].deleting /\ ~cr[c].ready
    /\ cr[c].applied # NoKey /\ ChildrenReady(c)
    /\ EmptyApply(c) => NoChildren(c)
    /\ src[AppliedRev(c)] \notin BrokenSrcs
    /\ cr' = [cr EXCEPT ![c].ready = TRUE, ![c].seq = @ + 1]
    /\ statusMsgs' = statusMsgs \cup
         {Msg(c, IF CheckObservedGen THEN cr[c].applied ELSE KeyOf(cr[c]), TRUE)}
    /\ everReady' = everReady \cup {<<c, cr[c].applied.epoch, AppliedRev(c)>>}
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, flaps, down, nsState, regEpoch, regTomb>>
    /\ UNCHANGED <<ackMsg, delMsg>> /\ UNCHANGED edge
    /\ UNCHANGED <<recvLatest, maxSeen, lastActive, markedOver>>

Degrade(c) ==
    /\ Up(c) /\ cr[c].exists /\ cr[c].ready /\ flaps[c] < MaxFlaps
    /\ cr' = [cr EXCEPT ![c].ready = FALSE, ![c].seq = @ + 1]
    /\ flaps' = [flaps EXCEPT ![c] = @ + 1]
    /\ statusMsgs' = statusMsgs \cup {Msg(c, cr[c].applied, FALSE)}
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, down, nsState, regEpoch, regTomb>> /\ UNCHANGED <<ackMsg, delMsg>>
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* Remove a child the applied revision no longer needs. With CheckServingGuard
\* this waits until the API settled the applied revision, so the revision that
\* serves, or that a cancellation would restore, keeps its children. An empty
\* compensation serves nothing, so it removes its children before it is ready.
Prune(c, o) ==
    /\ Up(c) /\ cr[c].exists /\ ~cr[c].deleting /\ AppliedRev(c) # 0
    /\ objs[c][o] # 0 /\ o \notin NeedRev(AppliedRev(c))
    /\ IF EmptyApply(c)
       THEN active.rev = 0
       ELSE cr[c].ready /\ (CheckServingGuard => cr[c].keep = AppliedRev(c))
    /\ objs' = [objs EXCEPT ![c][o] = 0]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, flaps, down, nsState, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* Deletion finalizer, in separate steps: tomb first, then children, then the CR.
DeletionKey(c) == KeyOf(cr[c])
TombWritten(c) == ~Newer(DeletionKey(c), tomb[c])

WriteTomb(c) ==
    /\ Up(c) /\ cr[c].exists /\ cr[c].deleting /\ ~TombWritten(c)
    /\ tomb' = [tomb EXCEPT ![c] = DeletionKey(c)]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, objs, flaps, down, nsState, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

DeleteChild(c, o) ==
    /\ Up(c) /\ cr[c].exists /\ cr[c].deleting /\ TombWritten(c)
    /\ objs[c][o] # 0
    /\ objs' = [objs EXCEPT ![c][o] = 0]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, flaps, down, nsState, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

RemoveCR(c) ==
    /\ Up(c) /\ cr[c].exists /\ cr[c].deleting /\ TombWritten(c)
    /\ \A o \in Objs : objs[c][o] = 0
    /\ cr' = [cr EXCEPT ![c] = NoCR]
    /\ UNCHANGED apiVars /\ UNCHANGED <<tomb, objs, flaps, down, nsState, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* The cell's deletion of an environment (operators/internal/envdeletion), run by the
\* operator's retirement controller: the registry closes, its writes drain, the namespace goes
\* with whatever it still holds, and the deletion's key is recorded in the barrier's record,
\* which the agent reads to confirm the retirement. The registration stays, with its
\* tombstone. With the registration's tombstone (CheckRegTomb) the controller runs on the
\* tombstone, whose key covers every release the cell can hold, since the deletion's revision
\* is the environment's last. Without it the close waits until the cell took the deletion's
\* retire: its release is marked at the deletion's key, or it holds none and its tomb is that
\* key.
TookDeletion(c) ==
    /\ \E p \in pending : p.cell = c /\ ~Newer(p, CellKey(c))
    /\ (cr[c].exists => cr[c].deleting)

\* The operator's retirement controller runs on the registration's tombstone, which is all it
\* sees of the deletion; without CheckRegTomb it runs on the deletion itself.
\* The barrier's record is one per environment and cell, and these steps are atomic here
\* because the barrier makes them so (formal/delivery/AbsenceProof.tla carries the detail):
\* - CloseRegistry from "None" is the record opened, held and closed with an empty label list
\*   (contract A4, A15);
\* - DeleteNamespace runs on the cell's one record once it is Closing and drained, or Deleted:
\*   the cleanup admission checks the record by its UID and generation and admits the
\*   operator's DELETE only of a namespace that record names, so an earlier record never
\*   deletes a namespace created after it (contract A16 a);
\* - the tomb DeleteNamespace records is MarkDeleted: absence proven by a live List from the API
\*   server, never the cache, and for an empty label list the proof that the List returned no
\*   namespace with the environment's label (contract A16 b).
CloseRegistry(c) ==
    /\ Up(c) /\ nsState[c] \in {"Live", "None"}
    /\ IF CheckRegTomb THEN CheckCloseOnTomb => regTomb[c] # NoKey
       ELSE desired.deleting /\ nsState[c] = "Live" /\ TookDeletion(c)
    /\ nsState' = [nsState EXCEPT ![c] = "Closed"]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, objs, flaps, down, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

DeleteNamespace(c) ==
    /\ Up(c) /\ nsState[c] = "Closed"
    /\ nsState' = [nsState EXCEPT ![c] = "Gone"]
    /\ tomb' = [tomb EXCEPT ![c] = IF CheckRegTomb THEN MaxKey(CellKey(c), regTomb[c]) ELSE CellKey(c)]
    /\ cr' = [cr EXCEPT ![c] = NoCR]
    /\ objs' = [objs EXCEPT ![c] = [o \in Objs |-> 0]]
    /\ UNCHANGED apiVars /\ UNCHANGED <<flaps, down, regEpoch, regTomb>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars


\* The tenant controller provisions the cell that serves: the registration at the epoch of its
\* placement first (RegisterCell), then the namespace (CreateNamespace). A cell the environment
\* left keeps the registration it had. The controller may act on a stale read of the
\* Environment, even after the deletion completed, so the namespace is created again unless the
\* registration's tombstone refuses it: the controller reads it first, and the cell's admission
\* refuses the namespace too. Each step is atomic here; in the cluster the admission policy
\* decides on its cached registrations, so a create that a stale cache admits right after the
\* tombstone is outside the model.
CreateNamespace(c) ==
    /\ Up(c) /\ nsState[c] \in {"None", "Gone"} /\ desired.cell = c
    \* The registration comes first, so every delivery namespace has one (contract A13).
    /\ regEpoch[c] # 0
    /\ CheckTombBeforeNamespace => regTomb[c] = NoKey
    /\ nsState' = [nsState EXCEPT ![c] = "Live"]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, regEpoch, regTomb, objs, flaps, down>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

RegisterCell(c) ==
    \* Redundant with regEpoch[c] < desired.epoch within these bounds, so it has no mutant: a
    \* tombstone is written only once the deletion fixed the epoch.
    /\ Up(c) /\ regTomb[c] = NoKey
    /\ desired.cell = c /\ regEpoch[c] < desired.epoch
    /\ regEpoch' = [regEpoch EXCEPT ![c] = desired.epoch]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, nsState, regTomb, objs, flaps, down>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

\* Once the API recorded a deletion, core writes a tombstone at the deletion's epoch on the
\* registration of every cell the deletion waits for, creating a registration that holds only
\* the tombstone where the cell has none, at the deletion's epoch; a registration the cell holds
\* keeps its epoch, and only its tombstone rises. It is never lowered or removed.
WriteRegTomb(c) ==
    /\ CheckRegTomb /\ Up(c) /\ desired.deleting
    /\ \E p \in pending : p.cell = c
    /\ Newer(DesiredKey, regTomb[c])
    /\ regTomb' = [regTomb EXCEPT ![c] = DesiredKey]
    /\ regEpoch' = [regEpoch EXCEPT ![c] = IF @ = 0 THEN desired.epoch ELSE @]
    /\ UNCHANGED apiVars /\ UNCHANGED <<cr, tomb, nsState, objs, flaps, down>> /\ UNCHANGED msgVars
    /\ UNCHANGED edge /\ UNCHANGED ghostVars

-----------------------------------------------------------------------------
CellStep(c) ==
    \/ WriteLatest(c) \/ ReportHeld(c) \/ StartApply(c) \/ BecomeReady(c)
    \/ LearnSettled(c) \/ WriteTomb(c) \/ RemoveCR(c) \/ ReportDeleted(c)
    \/ \E o \in Objs : ApplyChild(c, o) \/ Prune(c, o) \/ DeleteChild(c, o)
    \/ CloseRegistry(c) \/ DeleteNamespace(c) \/ CreateNamespace(c) \/ RegisterCell(c)
    \/ WriteRegTomb(c)

Next ==
    \/ Deploy \/ Cancel \/ Move \/ Retire \/ Delete
    \/ Receive \/ Activate \/ SettleEmpty \/ ReadRoute \/ PublishRoute
    \/ \E c \in Cells :
         \/ CellStep(c) \/ Write(c) \/ Degrade(c) \/ LoseCell(c)
         \/ RecvAck(c) \/ LoseAck(c) \/ ConfirmDeleted(c) \/ LoseDel(c) \/ PrematureAck(c)

Spec == Init /\ [][Next]_vars

\* Moves only, so a return to the first cell (A, B, A) is reachable within the
\* bounds and checked to complete (DeliveryProgress, progress-return.cfg).
ReturnNext ==
    \/ Move \/ Retire
    \/ Receive \/ Activate \/ ReadRoute \/ PublishRoute
    \/ \E c \in Cells :
         \/ CellStep(c) \/ Write(c)
         \/ RecvAck(c) \/ LoseAck(c)
         \/ ConfirmDeleted(c) \/ LoseDel(c)

ReturnSpec == Init /\ [][ReturnNext]_vars

Symmetry == Permutations(Cells)

-----------------------------------------------------------------------------
(* Safety properties. *)

\* A cell's resource always holds the newest spec ever written there.
NoRegressiveWrite ==
    \A c \in Cells : cr[c].exists => KeyOf(cr[c]) = maxSeen[c]

\* What a cell holds never goes back, so a delayed read-back stays true.
CellKeyMonotone == [][\A c \in Cells : ~Newer(CellKey(c), CellKey(c)')]_vars

\* The API never confirms a key a cell does not hold.
AckTruthful == \A c \in Cells : ~Newer(acked[c], CellKey(c))

\* The serving revision was really ready in that cell, at that epoch.
NoFalseActivation ==
    active.rev # 0 => <<active.cell, active.epoch, active.rev>> \in everReady

\* At the moment of activation, the newest report the API has received from
\* that cell says the activated revision is ready (B19).
ActivationOnLatestHealth ==
    [][(active'.rev # 0 /\ active'.rev # active.rev) =>
         LET m == recvLatest'[active'.cell]
         IN m.ready /\ m.rev = active'.rev /\ m.epoch = active'.epoch]_vars

\* Every activation activates the revision desired at that moment.
ActivationOfDesired ==
    [][(active'.rev # 0 /\ active'.rev # active.rev) =>
         (active'.rev = desired.rev /\ active'.epoch = desired.epoch)]_vars

\* What serves was never cancelled, and is never the empty content.
ServedNeverCancelled ==
    active.rev # 0 => (src[active.rev] # 0 /\ src[active.rev] \notin cancelledSrc)

\* The serving pointer only moves forward, and is cleared when the environment goes.
ActivationMonotonic == [][active'.rev >= active.rev \/ desired'.gone]_vars
GoneClearsActive == desired.gone => active.rev = 0

\* Every child the serving revision needs exists in the cell that serves it
\* (B8, B14, B21).
ServingObjectsIntact ==
    (active.rev # 0 /\ ~desired.deleting) =>
        \A o \in NeedRev(active.rev) : objs[active.cell][o] # 0

\* The cell the edge sends traffic to holds the environment and every child of
\* the last revision activated there (B22).
TrafficTargetIntact ==
    (edge # None /\ ~desired.deleting) =>
        /\ cr[edge].exists /\ ~cr[edge].deleting
        /\ \A o \in NeedRev(lastActive[edge]) : objs[edge][o] # 0

\* A cell that holds anything of the environment is one the API still tracks:
\* the desired cell, a cell to retire, or a pending deletion. In particular a
\* cell lost for good keeps its deletion pending.
Holds(c) == cr[c].exists \/ \E o \in Objs : objs[c][o] # 0
NoForgottenCell ==
    \A c \in Cells : Holds(c) =>
        (c = desired.cell \/ c \in toRetire \/ \E p \in pending : p.cell = c)

\* Once the environment is gone, nothing of it is left in any cell.
NoLeftoverAfterDelete == desired.gone => \A c \in Cells : ~Holds(c) /\ nsState[c] # "Live"

\* An empty compensation settles with nothing serving and no child left.
EmptySettlementClean ==
    (~desired.deleting /\ Idle /\ src[desired.rev] = 0) =>
        (active.rev = 0 /\ NoChildren(desired.cell))

\* Each operation is compensated at most once, and a compensation is never
\* itself compensated.
CompensationOnce == \A r \in comp : r > 1 /\ r - 1 \notin comp

\* During a deletion, every cell asked to delete that may still hold something
\* stays pending, and the environment is gone exactly when nothing is pending.
DeletionTracked ==
    desired.deleting =>
      /\ (desired.gone <=> pending = {})
      /\ \A c \in Cells :
           (Cmd("delete", c, DesiredKey) \in sent /\
            (Holds(c) \/ Newer(DesiredKey, tomb[c]))) =>
             [cell |-> c, epoch |-> desired.epoch, rev |-> desired.rev] \in pending

\* A pending deletion leaves the list only on a deletion report at least as new.
DeletionConfirmedBeforeClear ==
    [][\A p \in pending :
         (desired.deleting /\ p \notin pending') =>
           (delMsg[p.cell] # NoKey /\ ~Newer(p, delMsg[p.cell]))]_vars

\* A cell is asked to retire only once the destination serves and the edge
\* confirmed the route to it.
RetirementAfterTransfer ==
    [][(~desired.deleting /\ ~desired'.deleting /\ pending' \ pending # {}) =>
        (active.rev # 0 /\ active.cell = desired.cell /\ active.epoch = desired.epoch /\
         routeAck = active.cell /\ edge = active.cell)]_vars

\* A child leaves a cell only when the release no longer needs it (Prune), when a retire
\* marked the release at a key that covers the one it held, or with the namespace of a
\* closed registry whose release, if any, a retire marked that way.
ChildRemovalAllowed(c, o) ==
    \/ cr[c].exists /\ ~cr[c].deleting /\ o \notin NeedRev(AppliedRev(c))
    \/ cr[c].deleting /\ ~Newer(markedOver[c], KeyOf(cr[c]))
    \/ nsState[c] = "Closed" /\ (cr[c].exists =>
          IF CheckRegTomb THEN ~Newer(KeyOf(cr[c]), regTomb[c])
          ELSE cr[c].deleting /\ ~Newer(markedOver[c], KeyOf(cr[c])))

NoLiveChildDeleted ==
    [][\A c \in Cells : \A o \in Objs :
         (objs[c][o] # 0 /\ objs'[c][o] = 0) => ChildRemovalAllowed(c, o)]_vars

\* A release marked for deletion carries a key at least as new as the one it held.
RetireCoversHeld == \A c \in Cells : cr[c].deleting => ~Newer(markedOver[c], KeyOf(cr[c]))

TypeOK ==
    /\ desired.rev \in 1..RevLimit /\ desired.epoch \in 1..MaxEpoch
    /\ desired.cell \in Cells /\ desired.deleting \in BOOLEAN /\ desired.gone \in BOOLEAN
    /\ src \in [1..RevLimit -> 0..RevLimit]
    /\ comp \subseteq 1..RevLimit /\ cancelledSrc \subseteq 0..RevLimit
    /\ active.rev \in 0..RevLimit /\ settled.rev \in 0..RevLimit
    /\ active.rev # 0 => active.cell \in Cells
    /\ routeWant \in Cells \cup {None} /\ routeAck \in Cells \cup {None}
    /\ edge \in Cells \cup {None}
    /\ \A c \in Cells :
         /\ flaps[c] \in 0..MaxFlaps
         /\ cr[c].keep \in 0..RevLimit /\ cr[c].seq \in Nat
         /\ \A o \in Objs : objs[c][o] \in 0..RevLimit
         /\ nsState[c] \in {"None", "Live", "Closed", "Gone"}
         /\ regEpoch[c] \in 0..MaxEpoch /\ regTomb[c].epoch \in 0..MaxEpoch
    /\ \A p \in pending : p.cell \in Cells
    /\ \A m \in statusMsgs : m.cell \in Cells /\ m.ready \in BOOLEAN
=============================================================================
