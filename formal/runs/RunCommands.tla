---------------------------- MODULE RunCommands ----------------------------
(***************************************************************************)
(* What surrounds one run in WorkflowRun.tla: the requests that create it, *)
(* the placement the run goes to, and the commands the API sends the cell  *)
(* about it.                                                               *)
(*                                                                         *)
(* Requests. A StartRun or a retry is identified by (environment,          *)
(* operation, component) and carries a digest of its content. Two requests *)
(* with that identity may run at once, and a client may send the same one  *)
(* again. The first one creates the run; a later one with the same digest  *)
(* gets the same run back, and one with another digest gets 409. Each      *)
(* request reads the record, takes the advisory lock of the identity, and  *)
(* reads again under the lock before it inserts (ReplayRecheck).           *)
(*                                                                         *)
(* Placement. The environment's placement may move to another cell at any  *)
(* time (an admission operation). A placement is a cell and an epoch that *)
(* every move increases, so a move back to the first cell is a placement  *)
(* of its own. A retry is refused when the placement moved since the       *)
(* previous attempt (RetryKeepsPlacement), compared by epoch as well as by *)
(* cell (PlacementEpoch); the readmission in the new placement belongs to  *)
(* the admission.                                                          *)
(*                                                                         *)
(* Commands. The API writes a command of a generation (1 start, 2 stop) in *)
(* an outbox; the delivery loop sends it until the cell acknowledges it.   *)
(* The cell applies a command once, acknowledges it, and reports the facts *)
(* it observes; acknowledgements and reports arrive late, twice, or in any *)
(* order. A report ahead of its acknowledgement gets "ahead" and leaves no *)
(* state in the API; the agent reports the latest fact it applied again,   *)
(* until the API accepts it (the delivery outbox's status binding works    *)
(* the same way). A report older than what the API holds is ignored; the   *)
(* outbox keeps a command until its acknowledgement.                       *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Requests,            \* concurrent requests with the same identity
    ReplayRecheck,       \* the request reads the record again under the advisory lock
    DigestChecked,       \* a replay with another digest gets 409
    RetryKeepsPlacement, \* a retry is refused when the placement moved since the first attempt
    PlacementEpoch,      \* ... compared by cell and epoch; FALSE compares the cell only
    AheadReReported,     \* "ahead" keeps nothing and the agent reports its latest fact again until
                         \* it is accepted; FALSE is the API keeping the last ahead report to arrive
    OutboxUntilAck,      \* the outbox keeps a command until its acknowledgement
    StaleIgnored         \* a report older than the API's view is ignored

Digests == {"d1", "d2"}
Cells == {"A", "B"}
MaxEpoch == 3            \* two moves: enough to go away and come back
None == "none"
NoPlace == <<>>          \* no placement recorded yet

VARIABLES
    \* Requests.
    rq,          \* rq[q]: "new", "read" (read the record, none found), "locked", or a result
    digestOf,    \* digestOf[q]: the request's content digest
    lockHolder,  \* who holds the advisory lock of the identity, or None
    record,      \* the run record of the identity: None or the digest it was created with
    inserts,     \* how many run records were inserted for the identity
    answers,     \* answers[q]: what the request answered: None, "created", "replay" or "conflict"
    \* Placement and retry.
    place,       \* the environment's current placement: <<cell, epoch>>
    firstCell,   \* the placement of the first attempt, or NoPlace
    retryCell,   \* the placement a retry was sent to, or NoPlace
    placeAtRetry,\* the placement when the retry was accepted, or NoPlace
    \* Commands.
    outbox,      \* generations of commands written and not yet acknowledged (or not dropped)
    gen,         \* the highest generation the API wrote
    wire,        \* commands in flight to the cell (generations)
    applied,     \* the highest generation the cell applied
    acks,        \* acknowledgements in flight to the API (generations)
    reports,     \* reports in flight to the API (the generation each describes)
    acked,       \* the highest generation the API saw acknowledged
    pendingFact, \* with AheadReReported off only: the last ahead report to arrive, kept, or 0
    fact         \* the highest generation whose report the API accepted

vars == <<rq, digestOf, lockHolder, record, inserts, answers, place, firstCell, retryCell,
          placeAtRetry, outbox, gen, wire, applied, acks, reports, acked, pendingFact, fact>>
reqVars == <<rq, digestOf, lockHolder, record, inserts, answers>>
placeVars == <<place, firstCell, retryCell, placeAtRetry>>
cmdVars == <<outbox, gen, wire, applied, acks, reports, acked, pendingFact, fact>>

Init ==
    /\ rq = [q \in Requests |-> "new"]
    /\ digestOf \in [Requests -> Digests]
    /\ lockHolder = None /\ record = None /\ inserts = 0
    /\ answers = [q \in Requests |-> None]
    /\ place = <<"A", 1>> /\ firstCell = NoPlace /\ retryCell = NoPlace /\ placeAtRetry = NoPlace
    /\ outbox = {} /\ gen = 0 /\ wire = {} /\ applied = 0
    /\ acks = {} /\ reports = {} /\ acked = 0 /\ pendingFact = 0 /\ fact = 0

(***************************************************************************)
(* Requests.                                                               *)
(***************************************************************************)

Answer(q) ==
    IF ~DigestChecked \/ record = digestOf[q] THEN "replay" ELSE "conflict"

\* The request reads the record before taking the lock.
Read(q) ==
    /\ rq[q] = "new"
    /\ IF record # None
         THEN /\ rq' = [rq EXCEPT ![q] = "done"]
              /\ answers' = [answers EXCEPT ![q] = Answer(q)]
         ELSE /\ rq' = [rq EXCEPT ![q] = "read"]
              /\ UNCHANGED answers
    /\ UNCHANGED <<digestOf, lockHolder, record, inserts, placeVars, cmdVars>>

Lock(q) ==
    /\ rq[q] = "read" /\ lockHolder = None
    /\ lockHolder' = q /\ rq' = [rq EXCEPT ![q] = "locked"]
    /\ UNCHANGED <<digestOf, record, inserts, answers, placeVars, cmdVars>>

\* Under the lock: insert the run (the record, the reservation and the start command in one
\* transaction), or answer from the record a concurrent request inserted.
Insert(q) ==
    /\ rq[q] = "locked"
    /\ IF ReplayRecheck /\ record # None
         THEN /\ answers' = [answers EXCEPT ![q] = Answer(q)]
              /\ UNCHANGED <<record, inserts, firstCell, outbox, gen>>
         ELSE /\ record' = digestOf[q] /\ inserts' = inserts + 1
              /\ answers' = [answers EXCEPT ![q] = "created"]
              /\ firstCell' = IF firstCell = NoPlace THEN place ELSE firstCell
              /\ gen' = IF gen = 0 THEN 1 ELSE gen
              /\ outbox' = IF gen = 0 THEN {1} ELSE outbox
    /\ rq' = [rq EXCEPT ![q] = "done"] /\ lockHolder' = None
    /\ UNCHANGED <<digestOf, place, retryCell, placeAtRetry, wire, applied, acks, reports,
                   acked, pendingFact, fact>>

\* The client sends the same request again (a new attempt of the same call).
Resend(q) ==
    /\ rq[q] = "done" /\ answers[q] # None
    /\ rq' = [rq EXCEPT ![q] = "new"]
    /\ UNCHANGED <<digestOf, lockHolder, record, inserts, answers, placeVars, cmdVars>>

(***************************************************************************)
(* Placement and retry.                                                    *)
(***************************************************************************)

Move ==
    /\ place[2] < MaxEpoch
    /\ \E c \in Cells \ {place[1]} : place' = <<c, place[2] + 1>>
    /\ UNCHANGED <<reqVars, firstCell, retryCell, placeAtRetry, cmdVars>>

\* A retry of the first attempt, once it ended (WorkflowRun.tla checks when). It goes to the
\* first attempt's placement, so it is refused when the placement moved, even back to the same cell.
Retry ==
    /\ firstCell # NoPlace /\ retryCell = NoPlace
    /\ RetryKeepsPlacement => IF PlacementEpoch THEN place = firstCell ELSE place[1] = firstCell[1]
    /\ retryCell' = firstCell /\ placeAtRetry' = place
    /\ UNCHANGED <<reqVars, place, firstCell, cmdVars>>

(***************************************************************************)
(* Commands.                                                               *)
(***************************************************************************)

\* The API writes the stop command (a cancel, or the stop after a terminal).
WriteStop ==
    /\ gen = 1
    /\ gen' = 2 /\ outbox' = outbox \cup {2}
    /\ UNCHANGED <<reqVars, placeVars, wire, applied, acks, reports, acked, pendingFact, fact>>

\* The delivery loop sends a command of the outbox, and sends it again after every timeout, with
\* backoff and no limit on the attempts, until the acknowledgement arrives. It cannot tell whether
\* an earlier send is still on its way: a duplicate on the wire is the same message.
Send(g) ==
    /\ g \in outbox
    /\ wire' = wire \cup {g}
    /\ outbox' = IF OutboxUntilAck THEN outbox ELSE outbox \ {g}
    /\ UNCHANGED <<reqVars, placeVars, gen, applied, acks, reports, acked, pendingFact, fact>>

\* A command is lost on the way.
Lose(g) ==
    /\ g \in wire
    /\ wire' = wire \ {g}
    /\ UNCHANGED <<reqVars, placeVars, outbox, gen, applied, acks, reports, acked, pendingFact,
                   fact>>

\* The cell applies a command it has not applied yet (once), acknowledges it and reports what
\* it observes; a command it already applied is only acknowledged again.
Apply(g) ==
    /\ g \in wire
    /\ wire' = wire \ {g}
    /\ IF g > applied
         THEN /\ applied' = g /\ reports' = reports \cup {g}
         ELSE UNCHANGED <<applied, reports>>
    /\ acks' = acks \cup {g}
    /\ UNCHANGED <<reqVars, placeVars, outbox, gen, acked, pendingFact, fact>>

\* An acknowledgement arrives (it may also stay in flight and arrive again).
AckArrive(g) ==
    /\ g \in acks
    /\ \/ acks' = acks \ {g}
       \/ UNCHANGED acks
    /\ acked' = IF g > acked THEN g ELSE acked
    /\ outbox' = {x \in outbox : x > g}
    /\ IF pendingFact # 0 /\ pendingFact <= g
         THEN /\ fact' = IF pendingFact > fact THEN pendingFact ELSE fact
              /\ pendingFact' = 0
         ELSE UNCHANGED <<fact, pendingFact>>
    /\ UNCHANGED <<reqVars, placeVars, gen, wire, applied, reports>>

\* The agent reports the latest fact it applied again, until the API accepts it: it hears the
\* outcome of each report, and an "ahead" or a lost answer leaves it unaccepted.
ReReport ==
    /\ AheadReReported /\ applied > fact
    /\ reports' = reports \cup {applied}
    /\ UNCHANGED <<reqVars, placeVars, outbox, gen, wire, applied, acks, acked, pendingFact, fact>>

\* A report arrives (it may also stay in flight and arrive again): accepted when its command is
\* acknowledged, answered "ahead" when its command is not (kept only with AheadReReported off),
\* ignored when older than what the API holds.
ReportArrive(g) ==
    /\ g \in reports
    /\ \/ reports' = reports \ {g}
       \/ UNCHANGED reports
    /\ IF StaleIgnored /\ g <= fact
         THEN UNCHANGED <<fact, pendingFact>>
         ELSE IF g <= acked
                THEN /\ fact' = g
                     /\ UNCHANGED pendingFact
                ELSE /\ pendingFact' = IF AheadReReported THEN pendingFact ELSE g
                     /\ UNCHANGED fact
    /\ UNCHANGED <<reqVars, placeVars, outbox, gen, wire, applied, acks, acked>>

Next ==
    \/ \E q \in Requests : Read(q) \/ Lock(q) \/ Insert(q) \/ Resend(q)
    \/ Move \/ Retry \/ WriteStop \/ ReReport
    \/ \E g \in 1..2 : Send(g) \/ Lose(g) \/ Apply(g) \/ AckArrive(g) \/ ReportArrive(g)

Spec == Init /\ [][Next]_vars

\* A fair-lossy link: the network may lose any message any number of times, but a command sent
\* again and again is eventually applied (strong fairness of Apply). The delivery loop and the
\* arrivals are fair.
LiveSpec ==
    /\ Spec
    /\ \A g \in 1..2 : WF_vars(Send(g)) /\ SF_vars(Apply(g)) /\ WF_vars(AckArrive(g))
                       /\ WF_vars(ReportArrive(g))
    /\ WF_vars(ReReport)

(***************************************************************************)
(* Properties.                                                             *)
(***************************************************************************)

TypeOK == inserts \in 0..3 /\ acked \in 0..2 /\ fact \in 0..2 /\ applied \in 0..2

\* One run per identity; every answer about it names it, and a different content gets 409.
OneRunPerIdentity == inserts <= 1
ReplayMatchesContent ==
    \A q \in Requests : answers[q] = "replay" => record = digestOf[q]

\* A retry runs where the environment is placed when it is accepted.
RetryInCurrentPlacement == retryCell # NoPlace => retryCell = placeAtRetry

\* The API's view of the cell never runs ahead of what the cell applied and never goes back.
FactIsApplied == fact <= applied /\ pendingFact <= applied
FactNeverRegresses == [][fact' >= fact]_vars
\* A report older than the API's fact, arriving after a newer one, leaves the fact as it is.
OldReportKeepsFact == [][\A g \in 1..2 : ReportArrive(g) /\ g < fact => fact' = fact]_vars

\* Every command the API wrote is applied, and the API accepts the report of the last one.
CommandsApplied == gen = 2 ~> applied = 2
StopFactAccepted == applied = 2 ~> fact = 2

=============================================================================
