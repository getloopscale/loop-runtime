----------------------------- MODULE CellDeadlines -----------------------------
(*
 The deadlines of delivery operations under the cells' observation (plan section 4.5,
 #1094). Each cell has one environment here, with one operation in flight and one
 deadline. A cell starts in ObservationUnknown; the API sees it again only when an
 observation session comes up.

 The rules:
   - no terminal decision about an environment while its cell's observation is
     unknown, and its deadline does not run then;
   - a slice of time counts only on a report newer than the last one counted (the
     cell's report_seq), and only for an environment that report carries in full;
   - an interruption ends the interval: the first report after it is a new reference,
     with no credit for the gap;
   - a cell that is down does not hold the others back.

 Time is a tick counter; the deadline is a number of ticks. Reports go over the
 observation session, so a cell sends only while its session is up. A report carries
 the environment's full status or leaves it out. The network may deliver a report
 twice, or after the session that sent it ended. The liveness checks leave the second
 delivery out: it changes nothing a decision waits for, and it multiplies the states.

 What each configuration checks. Every guard and every update of a cell's actions
 (Connect, Lose, Send, Deliver, Fail, Settle) reads only that cell's variables and the
 clock now; the one exception is Decidable with PerCell off, which is the mutant. The
 four safety invariants are each a conjunction over cells of a predicate on one cell's
 variables. The clock is shared: Tick moves it for every cell at once, and a cell's
 reports carry it. So the reduction to one cell is not taken as sound by itself, and
 safety is checked twice:
   - cell-deadlines: 1 cell, Budget 2, MaxTicks 3, MaxSessions 2, MaxReports 2, with a
     second delivery;
   - cell-deadlines-two-cells: 2 cells sharing the clock, Budget 2, MaxTicks 2,
     MaxSessions 2, MaxReports 1 (every report carries the environment), with a second
     delivery, under the symmetry of the cells.
 The liveness Independent (a cell that stays up gets its operation decided whatever
 the other does) needs two cells: cell-deadlines-liveness, 2 cells, Budget 1,
 MaxTicks 1, MaxSessions 2, MaxReports 1, without a second delivery. Each result is
 "checked for these bounds, no violation", nothing more.
*)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    Cells,           \* one environment per cell, named by its cell
    Budget,          \* the deadline, in ticks
    MaxTicks,
    MaxSessions,     \* observation sessions of each cell
    MaxReports,      \* reports of one session
    Redeliver,       \* the network may deliver a report twice
    CheckCarried,    \* a report counts only for an environment it carries
    CheckSeq,        \* a report counts only when newer than the last one counted
    CheckSession,    \* a report of an ended session counts nothing
    NoRetroCredit,   \* the first report after an interruption is a new reference
    CheckObserved,   \* no terminal decision while the cell's observation is unknown
    CheckEnvObserved,\* a decision needs the environment itself observed in the session
    PerCell          \* a decision waits only for its own cell

VARIABLES
    now,
    avail,       \* [Cells -> BOOLEAN]: the API holds a current observation
    acked,       \* [Cells -> BOOLEAN]: the cell confirmed the environment's apply (ACK)
    sess,        \* [Cells -> 1..MaxSessions]
    seq,         \* [Cells -> Nat]: the cell's last report_seq
    burst,       \* [Cells -> Nat]: reports sent in the current session
    msgs,        \* reports in flight: [cell, seq, sess, carries, at]
    lastSeq,     \* [Cells -> Nat]: the report_seq last counted for the environment
    lastAt,      \* [Cells -> Nat]: when the last counted report was taken
    lastSess,    \* [Cells -> Nat]: in which session
    consumed,    \* [Cells -> Nat]
    outcome,     \* [Cells -> {"open", "failed", "settled"}]
    observed,    \* ghost: [Cells -> Nat], ticks the cell spent observed
    counted,     \* ghost: [Cells -> Nat], reports counted for the environment
    carriedSeqs, \* ghost: [Cells -> SUBSET Nat], report_seqs counted that carry it
    blind,       \* ghost: a terminal decision taken while its cell was unknown
    unseen       \* ghost: a deadline consumed while its cell was unknown

vars == <<now, avail, acked, sess, seq, burst, msgs, lastSeq, lastAt, lastSess, consumed, outcome,
          observed, counted, carriedSeqs, blind, unseen>>

Init ==
    /\ now = 0
    /\ avail = [c \in Cells |-> FALSE] /\ acked = [c \in Cells |-> FALSE]
    /\ sess = [c \in Cells |-> 1]
    /\ seq = [c \in Cells |-> 0] /\ burst = [c \in Cells |-> 0] /\ msgs = {}
    /\ lastSeq = [c \in Cells |-> 0] /\ lastAt = [c \in Cells |-> 0]
    /\ lastSess = [c \in Cells |-> 0] /\ consumed = [c \in Cells |-> 0]
    /\ outcome = [c \in Cells |-> "open"]
    /\ observed = [c \in Cells |-> 0] /\ counted = [c \in Cells |-> 0]
    /\ carriedSeqs = [c \in Cells |-> {}] /\ blind = FALSE /\ unseen = FALSE

Tick ==
    /\ now < MaxTicks
    /\ now' = now + 1
    /\ observed' = [c \in Cells |-> IF avail[c] THEN observed[c] + 1 ELSE observed[c]]
    /\ UNCHANGED <<avail, acked, sess, seq, burst, msgs, lastSeq, lastAt, lastSess, consumed, outcome,
                   counted, carriedSeqs, blind, unseen>>

\* The cell's observation comes up, and drops; the next one is a new session.
Connect(c) ==
    /\ ~avail[c] /\ avail' = [avail EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<now, acked, sess, seq, burst, msgs, lastSeq, lastAt, lastSess, consumed, outcome,
                   observed, counted, carriedSeqs, blind, unseen>>

Lose(c) ==
    /\ avail[c] /\ sess[c] < MaxSessions
    /\ avail' = [avail EXCEPT ![c] = FALSE] /\ sess' = [sess EXCEPT ![c] = sess[c] + 1]
    /\ burst' = [burst EXCEPT ![c] = 0]
    /\ UNCHANGED <<now, acked, seq, msgs, lastSeq, lastAt, lastSess, consumed, outcome, observed,
                   counted, carriedSeqs, blind, unseen>>

\* The cell confirms the environment's apply. Until then the API holds no status of it,
\* its progress deadline does not run, and it holds back nothing else: the cell's
\* observation does not wait for an environment the cell has not confirmed. Nothing
\* makes the confirmation come.
Ack(c) ==
    /\ ~acked[c] /\ acked' = [acked EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<now, avail, sess, seq, burst, msgs, lastSeq, lastAt, lastSess, consumed,
                   outcome, observed, counted, carriedSeqs, blind, unseen>>

\* The cell sends a report over its session, with its environment's full status or
\* without it. The last report of a session's bound carries the environment, so that
\* the bound does not stand for a cell that never reports it (H1).
Send(c, carries) ==
    /\ avail[c] /\ burst[c] < MaxReports
    /\ ~carries => burst[c] < MaxReports - 1
    /\ carries => acked[c]
    /\ seq' = [seq EXCEPT ![c] = seq[c] + 1] /\ burst' = [burst EXCEPT ![c] = burst[c] + 1]
    /\ msgs' = msgs \cup {[cell |-> c, seq |-> seq[c] + 1, sess |-> sess[c],
                           carries |-> carries, at |-> now]}
    /\ UNCHANGED <<now, avail, acked, sess, lastSeq, lastAt, lastSess, consumed, outcome, observed,
                   counted, carriedSeqs, blind, unseen>>

\* The API takes a report; with keep, the network delivers it again later.
Counts(m) ==
    /\ CheckCarried => m.carries
    /\ CheckSeq => m.seq > lastSeq[m.cell]
    /\ CheckSession => m.sess = sess[m.cell] /\ avail[m.cell]
Deliver(m, keep) ==
    /\ m \in msgs
    /\ msgs' = IF keep THEN msgs ELSE msgs \ {m}
    /\ LET c == m.cell
           credit == IF lastSess[c] = m.sess \/ ~NoRetroCredit THEN m.at - lastAt[c] ELSE 0
       IN IF Counts(m) /\ outcome[c] = "open"
          THEN /\ consumed' = [consumed EXCEPT ![c] = consumed[c] + credit]
               /\ unseen' = (unseen \/ (credit > 0 /\ ~avail[c]))
               /\ lastSeq' = [lastSeq EXCEPT ![c] = m.seq]
               /\ lastAt' = [lastAt EXCEPT ![c] = m.at]
               /\ lastSess' = [lastSess EXCEPT ![c] = m.sess]
               /\ counted' = [counted EXCEPT ![c] = counted[c] + 1]
               /\ carriedSeqs' = [carriedSeqs EXCEPT ![c] =
                    IF m.carries THEN carriedSeqs[c] \cup {m.seq} ELSE carriedSeqs[c]]
          ELSE UNCHANGED <<consumed, unseen, lastSeq, lastAt, lastSess, counted, carriedSeqs>>
    /\ UNCHANGED <<now, avail, acked, sess, seq, burst, outcome, observed, blind>>

\* A decision about an environment needs its cell observed and, in that session, a counted
\* report that carried the environment: an environment confirmed but not yet reported
\* in the session is not decided, and it holds back no other environment.
EnvObserved(c) == acked[c] /\ lastSess[c] = sess[c]
Decidable(c) ==
    /\ IF PerCell THEN avail[c] ELSE \A d \in Cells : avail[d]
    /\ CheckEnvObserved => EnvObserved(c)

\* The deadline runs out: the operation fails.
Fail(c) ==
    /\ outcome[c] = "open" /\ consumed[c] >= Budget
    /\ CheckObserved => Decidable(c)
    /\ outcome' = [outcome EXCEPT ![c] = "failed"]
    /\ blind' = (blind \/ ~avail[c] \/ ~EnvObserved(c))
    /\ UNCHANGED <<now, avail, acked, sess, seq, burst, msgs, lastSeq, lastAt, lastSess, consumed,
                   observed, counted, carriedSeqs, unseen>>

\* A report of the current session showed the components Ready: the operation settles.
Settle(c) ==
    /\ outcome[c] = "open" /\ EnvObserved(c)
    /\ CheckObserved => Decidable(c)
    /\ outcome' = [outcome EXCEPT ![c] = "settled"]
    /\ blind' = (blind \/ ~avail[c] \/ ~EnvObserved(c))
    /\ UNCHANGED <<now, avail, acked, sess, seq, burst, msgs, lastSeq, lastAt, lastSess, consumed,
                   observed, counted, carriedSeqs, unseen>>

Next ==
    \/ Tick
    \/ \E c \in Cells : \/ Connect(c) \/ Lose(c) \/ Ack(c) \/ Fail(c) \/ Settle(c)
                        \/ Send(c, TRUE) \/ Send(c, FALSE)
    \/ \E m \in msgs, keep \in (IF Redeliver THEN BOOLEAN ELSE {FALSE}) : Deliver(m, keep)

SafetySpec == Init /\ [][Next]_vars

\* A cell that is up sends a report that carries its environment, the network delivers
\* it, and the environment of a cell that stays up settles (H1). Nothing makes a cell
\* come up: a cell may stay down for ever.
Report == [cell : Cells, seq : 1..(MaxReports * MaxSessions), sess : 1..MaxSessions,
           carries : BOOLEAN, at : 0..MaxTicks]
Fairness ==
    /\ \A c \in Cells : WF_vars(Send(c, TRUE)) /\ WF_vars(Settle(c))
    /\ \A m \in Report : WF_vars(Deliver(m, FALSE))
LiveSpec == SafetySpec /\ Fairness

----------------------------------------------------------------------------------
\* A deadline consumes only observed time.
ConsumedOnlyObservedTime == \A c \in Cells : consumed[c] <= observed[c]
\* Each counted report is a distinct report that carries the environment.
CountedOnlyCarryingReports == \A c \in Cells : counted[c] <= Cardinality(carriedSeqs[c])
\* No terminal decision about an environment whose cell is unknown, or that its cell
\* has not reported in the current session.
NoDecisionWhileUnknown == ~blind
\* No deadline runs while its cell is unknown.
NoConsumptionWhileUnknown == ~unseen

\* A cell that stays up gets its confirmed environment decided, whatever the other cells
\* do, and whether or not their environments were confirmed.
Independent == \A c \in Cells : <>[](avail[c] /\ acked[c]) => <>(outcome[c] # "open")

\* The cells are interchangeable: a safety check on two cells explores one of each pair
\* of states that differ only by the cells' names. Not used by the liveness checks.
CellSymmetry == Permutations(Cells)

TypeOK ==
    /\ now \in 0..MaxTicks
    /\ avail \in [Cells -> BOOLEAN] /\ acked \in [Cells -> BOOLEAN] /\ sess \in [Cells -> 1..MaxSessions]
    /\ burst \in [Cells -> 0..MaxReports]
    /\ outcome \in [Cells -> {"open", "failed", "settled"}]
    /\ blind \in BOOLEAN /\ unseen \in BOOLEAN
=================================================================================
