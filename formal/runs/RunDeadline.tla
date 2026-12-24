---------------------------- MODULE RunDeadline ----------------------------
(***************************************************************************)
(* How the output deadline of a run counts time (WorkflowRun.tla abstracts *)
(* it as Expire). The deadline counts only periods in which both the cell  *)
(* and the results service were observed: an outage of either, or of the  *)
(* core itself, adds nothing, and a report that was made before an outage  *)
(* and delivered after it does not stand for the time in between.          *)
(*                                                                         *)
(* The database evaluates the deadline once per slot of its own clock. A   *)
(* slot counts when, in that slot, a report of the cell made in that slot  *)
(* or the one before arrived (the agent stamps each report; the window     *)
(* absorbs the delivery delay and the clock skew), a probe of the results  *)
(* service completed, and the slot before had the same. The first such     *)
(* slot after the start or after a gap is the reference and counts zero.   *)
(*                                                                         *)
(* A report may arrive late, more than once, or never; either service may  *)
(* go down and come back at any moment; the core may skip evaluating a     *)
(* slot (it was down), which the next evaluation treats as a gap.          *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxSlot,          \* slots to explore
    Deadline,         \* counted slots after which the deadline runs out
    MaxFlips,         \* how many times each service may go down or come back
    FreshCheck,       \* a report counts only if made in this slot or the one before
    GapResets         \* a slot counts only if the slot before had a fresh pair after the start
                      \* (so the first slot after the start or a gap is the reference)

VARIABLES
    slot,         \* the database's current slot
    started,      \* the deadline started (the API saw the Job Complete)
    startSlot,    \* the slot it started in
    cellUp,       \* the cell's agent can observe and report right now
    resUp,        \* the results service can probe right now
    flips,        \* outages and recoveries so far
    inflight,     \* stamps (slots) of reports sent and not yet delivered
    cellFresh,    \* a fresh report arrived in this slot
    resFresh,     \* a probe completed in this slot
    prevPair,     \* the slot before had a fresh report and a probe
    credit,       \* slots counted
    expired,      \* the deadline ran out
    cellUpIn,     \* slots in which the cell was up at some moment (what really happened)
    resUpIn,      \* slots in which the results service was up at some moment
    credited      \* slots that counted

vars == <<slot, started, startSlot, cellUp, resUp, flips, inflight, cellFresh, resFresh, prevPair,
          credit, expired, cellUpIn, resUpIn, credited>>

Init ==
    /\ slot = 1 /\ started = FALSE /\ startSlot = 0
    /\ cellUp \in BOOLEAN /\ resUp \in BOOLEAN /\ flips = 0
    /\ inflight = {}
    /\ cellFresh = FALSE /\ resFresh = FALSE /\ prevPair = FALSE
    /\ credit = 0 /\ expired = FALSE
    /\ cellUpIn = IF cellUp THEN {1} ELSE {}
    /\ resUpIn = IF resUp THEN {1} ELSE {}
    /\ credited = {}

Start ==
    /\ ~started
    /\ started' = TRUE /\ startSlot' = slot
    /\ UNCHANGED <<slot, cellUp, resUp, flips, inflight, cellFresh, resFresh, prevPair, credit, expired,
                   cellUpIn, resUpIn, credited>>

\* Either service goes down or comes back.
FlipCell ==
    /\ flips < MaxFlips
    /\ flips' = flips + 1 /\ cellUp' = ~cellUp
    /\ cellUpIn' = IF ~cellUp THEN cellUpIn \cup {slot} ELSE cellUpIn
    /\ UNCHANGED <<slot, started, startSlot, resUp, inflight, cellFresh, resFresh, prevPair, credit,
                   expired, resUpIn, credited>>
FlipResults ==
    /\ flips < MaxFlips
    /\ flips' = flips + 1 /\ resUp' = ~resUp
    /\ resUpIn' = IF ~resUp THEN resUpIn \cup {slot} ELSE resUpIn
    /\ UNCHANGED <<slot, started, startSlot, cellUp, inflight, cellFresh, resFresh, prevPair, credit,
                   expired, cellUpIn, credited>>

\* The agent observes the run and sends a report stamped with the current slot.
Report ==
    /\ cellUp /\ slot \notin inflight
    /\ inflight' = inflight \cup {slot}
    /\ UNCHANGED <<slot, started, startSlot, cellUp, resUp, flips, cellFresh, resFresh, prevPair,
                   credit, expired, cellUpIn, resUpIn, credited>>

\* A report arrives, maybe late; it may stay in flight to arrive again (a repeated message).
Deliver(s) ==
    /\ s \in inflight
    /\ \/ inflight' = inflight \ {s}
       \/ UNCHANGED inflight
    /\ cellFresh' = (cellFresh \/ (FreshCheck => s + 1 >= slot))
    /\ UNCHANGED <<slot, started, startSlot, cellUp, resUp, flips, resFresh, prevPair, credit, expired,
                   cellUpIn, resUpIn, credited>>

\* The results service completes a probe: a read of the store and a write of the database.
Probe ==
    /\ resUp /\ ~resFresh
    /\ resFresh' = TRUE
    /\ UNCHANGED <<slot, started, startSlot, cellUp, resUp, flips, inflight, cellFresh, prevPair,
                   credit, expired, cellUpIn, resUpIn, credited>>

\* The database evaluates the slot and moves to the next one, or skips the evaluation because
\* the core was down (the next slot then sees a gap).
EndSlot ==
    /\ slot < MaxSlot
    /\ LET pair == cellFresh /\ resFresh
           counts == /\ started /\ ~expired /\ pair
                     /\ GapResets => prevPair
       IN \/ /\ credit' = IF counts THEN credit + 1 ELSE credit
             /\ credited' = IF counts THEN credited \cup {slot} ELSE credited
             /\ expired' = (expired \/ (counts /\ credit + 1 = Deadline))
             /\ prevPair' = (started /\ pair)
          \/ /\ UNCHANGED <<credit, credited, expired>>
             /\ prevPair' = FALSE
    /\ slot' = slot + 1
    /\ cellFresh' = FALSE /\ resFresh' = FALSE
    /\ cellUpIn' = IF cellUp THEN cellUpIn \cup {slot + 1} ELSE cellUpIn
    /\ resUpIn' = IF resUp THEN resUpIn \cup {slot + 1} ELSE resUpIn
    /\ UNCHANGED <<started, startSlot, cellUp, resUp, flips, inflight>>

Next == Start \/ FlipCell \/ FlipResults \/ Report \/ Probe \/ EndSlot \/ \E s \in inflight : Deliver(s)

Spec == Init /\ [][Next]_vars

TypeOK == slot \in 1..MaxSlot /\ credit \in 0..Deadline /\ inflight \subseteq 1..MaxSlot

\* Every counted slot s, and the slot before it, both came after the start and both had the
\* cell up (in that slot or the one before, the window a report may take) and the results
\* service up.
Observed(x) == (x \in cellUpIn \/ x - 1 \in cellUpIn) /\ x \in resUpIn
CreditIsObserved ==
    \A s \in credited :
        /\ s - 1 >= startSlot
        /\ Observed(s) /\ Observed(s - 1)

\* The deadline runs out only after Deadline counted slots.
ExpiresOnCredit == expired => Cardinality(credited) = Deadline

=============================================================================
