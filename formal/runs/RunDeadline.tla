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
(* Each report counts for one slot at most: a slot uses the fresh reports *)
(* that arrived in it and no earlier slot used (ReportOnce), so a report   *)
(* delivered twice does not stand for a second slot.                       *)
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
    GapResets,        \* a slot counts only if the slot before had a fresh pair after the start
                      \* (so the first slot after the start or a gap is the reference)
    ReportOnce,       \* a report already used by an earlier slot does not make a slot fresh
    OneReportPerSlot  \* the agent sends one report per slot, so a stamp names one report

VARIABLES
    slot,         \* the database's current slot
    started,      \* the deadline started (the API saw the Job Complete)
    startSlot,    \* the slot it started in
    cellUp,       \* the cell's agent can observe and report right now
    resUp,        \* the results service can probe right now
    flips,        \* outages and recoveries so far
    inflight,     \* stamps (slots) of reports sent and not yet delivered
    freshIn,      \* stamps of fresh reports that arrived in this slot
    used,         \* stamps of reports an earlier slot used
    resFresh,     \* a probe completed in this slot
    prevPair,     \* the slot before had a fresh report and a probe
    credit,       \* slots counted
    expired,      \* the deadline ran out
    cellUpIn,     \* slots in which the cell was up at some moment (what really happened)
    resUpIn,      \* slots in which the results service was up at some moment
    credited,     \* slots that counted
    creditedBy    \* <<slot, stamp>>: the reports each counted slot used

vars == <<slot, started, startSlot, cellUp, resUp, flips, inflight, freshIn, used, resFresh, prevPair,
          credit, expired, cellUpIn, resUpIn, credited, creditedBy>>

Init ==
    /\ slot = 1 /\ started = FALSE /\ startSlot = 0
    /\ cellUp \in BOOLEAN /\ resUp \in BOOLEAN /\ flips = 0
    /\ inflight = {}
    /\ freshIn = {} /\ used = {} /\ resFresh = FALSE /\ prevPair = FALSE
    /\ credit = 0 /\ expired = FALSE
    /\ cellUpIn = IF cellUp THEN {1} ELSE {}
    /\ resUpIn = IF resUp THEN {1} ELSE {}
    /\ credited = {} /\ creditedBy = {}

Start ==
    /\ ~started
    /\ started' = TRUE /\ startSlot' = slot
    /\ UNCHANGED <<slot, cellUp, resUp, flips, inflight, freshIn, used, resFresh, prevPair, credit,
                   expired, cellUpIn, resUpIn, credited, creditedBy>>

\* Either service goes down or comes back.
FlipCell ==
    /\ flips < MaxFlips
    /\ flips' = flips + 1 /\ cellUp' = ~cellUp
    /\ cellUpIn' = IF ~cellUp THEN cellUpIn \cup {slot} ELSE cellUpIn
    /\ UNCHANGED <<slot, started, startSlot, resUp, inflight, freshIn, used, resFresh, prevPair,
                   credit, expired, resUpIn, credited, creditedBy>>
FlipResults ==
    /\ flips < MaxFlips
    /\ flips' = flips + 1 /\ resUp' = ~resUp
    /\ resUpIn' = IF ~resUp THEN resUpIn \cup {slot} ELSE resUpIn
    /\ UNCHANGED <<slot, started, startSlot, cellUp, inflight, freshIn, used, resFresh, prevPair,
                   credit, expired, cellUpIn, credited, creditedBy>>

\* The agent observes the run and sends a report stamped with the current slot. A slot has one
\* report, so a stamp names one report (in the implementation each report has an identity of
\* its own; a second report of the same slot would add nothing the first one does not say).
Report ==
    /\ cellUp /\ slot \notin inflight
    /\ OneReportPerSlot => slot \notin freshIn
    /\ inflight' = inflight \cup {slot}
    /\ UNCHANGED <<slot, started, startSlot, cellUp, resUp, flips, freshIn, used, resFresh, prevPair,
                   credit, expired, cellUpIn, resUpIn, credited, creditedBy>>

\* A report arrives, maybe late; it may stay in flight to arrive again (a repeated message). It
\* is fresh when made in this slot or the one before, and, with ReportOnce, when no earlier slot
\* used it.
Deliver(s) ==
    /\ s \in inflight
    /\ \/ inflight' = inflight \ {s}
       \/ UNCHANGED inflight
    /\ LET fresh == (FreshCheck => s + 1 >= slot) /\ (ReportOnce => s \notin used)
       IN freshIn' = IF fresh THEN freshIn \cup {s} ELSE freshIn
    /\ UNCHANGED <<slot, started, startSlot, cellUp, resUp, flips, used, resFresh, prevPair, credit,
                   expired, cellUpIn, resUpIn, credited, creditedBy>>

\* The results service completes a probe: a read of the store and a write of the database.
Probe ==
    /\ resUp /\ ~resFresh
    /\ resFresh' = TRUE
    /\ UNCHANGED <<slot, started, startSlot, cellUp, resUp, flips, inflight, freshIn, used, prevPair,
                   credit, expired, cellUpIn, resUpIn, credited, creditedBy>>

\* The database evaluates the slot and moves to the next one, or skips the evaluation because
\* the core was down (the next slot then sees a gap). An evaluated slot uses the fresh reports
\* that arrived in it.
EndSlot ==
    /\ slot < MaxSlot
    /\ LET pair == freshIn # {} /\ resFresh
           counts == /\ started /\ ~expired /\ pair
                     /\ GapResets => prevPair
       IN \/ /\ credit' = IF counts THEN credit + 1 ELSE credit
             /\ credited' = IF counts THEN credited \cup {slot} ELSE credited
             /\ creditedBy' = IF counts THEN creditedBy \cup {<<slot, x>> : x \in freshIn}
                                       ELSE creditedBy
             /\ expired' = (expired \/ (counts /\ credit + 1 = Deadline))
             /\ prevPair' = (started /\ pair)
             /\ used' = used \cup freshIn
          \/ /\ UNCHANGED <<credit, credited, creditedBy, expired, used>>
             /\ prevPair' = FALSE
    /\ slot' = slot + 1
    /\ freshIn' = {} /\ resFresh' = FALSE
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

\* A stamp names one report: no report is sent with a stamp a delivered report already holds
\* (the case of R01 in the third review, where a second report of a slot was taken for the
\* first one and the deadline stopped counting).
OneReportPerStamp == [][Report => slot \notin freshIn \cup used]_vars

\* Each report counts for one slot at most.
ReportCountsOnce == \A a, b \in creditedBy : a[2] = b[2] => a[1] = b[1]

\* The deadline runs out only after Deadline counted slots.
ExpiresOnCredit == expired => Cardinality(credited) = Deadline

=============================================================================
