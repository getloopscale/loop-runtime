----------------------------- MODULE CellDeadlines -----------------------------
(*
 The deadlines of delivery operations under the cells' observation (plan section 4.5,
 #1094). Each cell has one environment here, with one operation in flight and one
 deadline. A cell starts in ObservationUnknown; the API sees it again only when an
 observation session comes up.

 The rules:
   - no terminal decision about an environment while its cell's observation is
     unknown, and its deadline does not run then;
   - the deadline is the operation's: a report counts only for the operation whose
     revision the cell confirmed, and a decision needs a report counted for the
     operation in flight;
   - a report that says the cell cannot observe the environment ends the interval as
     an interruption does: the next report that carries it is a new reference;
   - a slice of time counts only on a report newer than the last one counted (the
     cell's report_seq), and only for an environment that report carries in full;
   - an interruption ends the interval: the first report after it is a new reference,
     with no credit for the gap;
   - a cell that is down does not hold the others back.

 Time is a tick counter; the deadline is a number of ticks. Reports go over the
 observation session, so a cell sends only while its session is up. A report carries
 the environment's full status, leaves it out, or says it could not observe it.
 avail stands for the API holding a message of the cell's latest report younger than
 the observation timeout; how the code renews it is not the model's. The network may deliver a report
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

 The delivery deadline (#1481) runs before the acknowledgement: from the moment the
 operation's command is recorded until the cell confirms it, the API counts the time the
 cell was observed, on the cell's own reports (any report of its current session, newer
 than the last one counted for the deadline, whatever it carries), with the same rules as
 the progress deadline: no credit across an interruption, nothing while the cell is
 unknown. When it runs out before the acknowledgement, the operation fails, and only
 while the cell is observed. The acknowledgement ends it. DeliveryBudget 0 turns it off,
 as in the configurations written before it. cell-deadlines-delivery checks it, 1 cell,
 DeliveryBudget 2, MaxTicks 3, MaxSessions 2, MaxReports 2, with a second delivery, and
 cell-deadlines-delivery-reaches shows a delivery failure is reachable there.

 The next operation (MaxOps 2) and the report that says the environment could not be
 observed (Unavailable) are checked by cell-deadlines-operations, 1 cell, Budget 1,
 MaxTicks 3, MaxSessions 1, MaxReports 3, MaxOps 2, with a second delivery. The other
 configurations keep MaxOps 1 and Unavailable off: with one operation the rules of the
 operation hold trivially, and the unavailable report changes the counting only
 through the reference, which cell-deadlines-operations checks.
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
    PerCell,         \* a decision waits only for its own cell
    MaxOps,          \* operations of each environment, one after the other
    Unavailable,     \* a cell may report that it cannot observe its environment
    CheckOp,         \* a report counts only for the operation the cell confirmed
    CheckOpDecidable,\* a decision needs a report counted for the operation in flight
    ResetOnUnavailable, \* a counted unavailable report ends the interval
    DeliveryBudget,  \* the delivery deadline, in ticks; 0 turns it off
    CheckDeliverySeq,     \* a report counts for it only when newer than the last one counted
    CheckDeliverySession, \* a report of an ended session counts nothing for it
    DeliveryNewReference, \* the first report after an interruption is a new reference
    CheckDeliveryObserved, \* no delivery failure while the cell is unknown
    CheckDeliveryIssue,   \* a report taken before the command was recorded counts nothing for it
    CheckDeliveryUnacked, \* no delivery failure once the cell acknowledged
    CheckDeliveryCurrentOp, \* the acknowledgement that stops it is the current operation's
    CheckDeliverySpent,   \* no delivery failure before the deadline is spent
    CheckDeliveryAckOpen, \* an operation the deadline failed takes no acknowledgement
    DeliveryAccumulates,  \* each counted report adds its time to what the deadline consumed
    CheckDeliveryCountOpen, \* nothing counts for the deadline once the operation ended
    CheckDeliveryCountUnacked \* nothing counts for it once the cell acknowledged

VARIABLES
    now,
    avail,       \* [Cells -> BOOLEAN]: the API holds a current observation
    op,          \* [Cells -> 1..MaxOps]: the operation in flight, or the last one
    ackedOp,     \* [Cells -> 0..MaxOps]: the operation whose revision the cell confirmed (ACK)
    progOp,      \* [Cells -> 0..MaxOps]: the operation the counted time belongs to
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
    unseen,      \* ghost: a deadline consumed while its cell was unknown
    dark,        \* ghost: [Cells -> BOOLEAN], the last counted report said unobservable
    darkCredit,  \* ghost: time credited across a counted unavailable report
    delConsumed, \* [Cells -> Nat]: delivery time counted for the operation in flight
    delLastSeq,  \* [Cells -> Nat]: the cell's report_seq last counted for it
    delLastAt,   \* [Cells -> Nat]: when that report was taken
    delLastSess, \* [Cells -> Nat]: in which session (0: no reference)
    delObserved, \* ghost: [Cells -> Nat], ticks the cell spent observed before the ACK
    delUnseen,   \* ghost: delivery time credited while the cell was unknown
    delFailed,   \* ghost: an operation failed by its delivery deadline
    delCounted,  \* ghost: [Cells -> Nat], reports counted for the delivery deadline
    delSeqs,     \* ghost: [Cells -> SUBSET Nat], their report_seqs
    delStale,    \* ghost: a report of an ended session counted for the delivery deadline
    delEarly,    \* ghost: a report taken before the operation's command counted for it
    delLate,     \* ghost: a delivery failure of an operation the cell acknowledged
    delUnspent,  \* ghost: a delivery failure before the deadline was spent
    delAckClosed, \* ghost: an acknowledgement taken for an operation that already ended
    delAfterEnd, \* ghost: a report counted for the deadline after the operation ended or was acknowledged
    delPrior,    \* ghost: [Cells -> Nat], what the deadline consumed before the current reference
    delRefAt,    \* ghost: [Cells -> Nat], when the report that set the current reference was taken
    issuedAt     \* [Cells -> Nat]: the cell's report_seq when the operation's command was recorded

delVars == <<delConsumed, delLastSeq, delLastAt, delLastSess, delObserved, delUnseen, delFailed,
             delCounted, delSeqs, delStale, delEarly, delLate, delUnspent, delAckClosed, delAfterEnd, delPrior, delRefAt,
             issuedAt>>
vars == <<now, avail, op, ackedOp, progOp, sess, seq, burst, msgs, lastSeq, lastAt, lastSess,
          consumed, outcome, observed, counted, carriedSeqs, blind, unseen, dark, darkCredit, delVars>>

\* acked: the cell confirmed the revision of the operation in flight. Until then the
\* operation's deadline does not run and observed time is not its.
Acked(c) == ackedOp[c] = op[c]
\* The time the API counts for the operation in flight: what it counted for another one
\* is not this one's.
ConsumedNow(c) == IF progOp[c] = op[c] THEN consumed[c] ELSE 0

Init ==
    /\ now = 0
    /\ avail = [c \in Cells |-> FALSE]
    /\ op = [c \in Cells |-> 1] /\ ackedOp = [c \in Cells |-> 0] /\ progOp = [c \in Cells |-> 0]
    /\ sess = [c \in Cells |-> 1]
    /\ seq = [c \in Cells |-> 0] /\ burst = [c \in Cells |-> 0] /\ msgs = {}
    /\ lastSeq = [c \in Cells |-> 0] /\ lastAt = [c \in Cells |-> 0]
    /\ lastSess = [c \in Cells |-> 0] /\ consumed = [c \in Cells |-> 0]
    /\ outcome = [c \in Cells |-> "open"]
    /\ observed = [c \in Cells |-> 0] /\ counted = [c \in Cells |-> 0]
    /\ carriedSeqs = [c \in Cells |-> {}] /\ blind = FALSE /\ unseen = FALSE
    /\ dark = [c \in Cells |-> FALSE] /\ darkCredit = FALSE
    /\ delConsumed = [c \in Cells |-> 0] /\ delLastSeq = [c \in Cells |-> 0]
    /\ delLastAt = [c \in Cells |-> 0] /\ delLastSess = [c \in Cells |-> 0]
    /\ delObserved = [c \in Cells |-> 0] /\ delUnseen = FALSE /\ delFailed = FALSE
    /\ delCounted = [c \in Cells |-> 0] /\ delSeqs = [c \in Cells |-> {}]
    /\ delStale = FALSE /\ delEarly = FALSE /\ delLate = FALSE /\ issuedAt = [c \in Cells |-> 0]
    /\ delUnspent = FALSE /\ delAckClosed = FALSE /\ delAfterEnd = FALSE
    /\ delPrior = [c \in Cells |-> 0] /\ delRefAt = [c \in Cells |-> 0]

Tick ==
    /\ now < MaxTicks
    /\ now' = now + 1
    /\ observed' = [c \in Cells |-> IF avail[c] /\ Acked(c) THEN observed[c] + 1 ELSE observed[c]]
    /\ delObserved' = [c \in Cells |-> IF DeliveryBudget > 0 /\ avail[c] /\ ~Acked(c)
                                      THEN delObserved[c] + 1 ELSE delObserved[c]]
    /\ UNCHANGED <<avail, op, ackedOp, progOp, sess, seq, burst, msgs, lastSeq, lastAt, lastSess,
                   consumed, outcome, counted, carriedSeqs, blind, unseen, dark, darkCredit,
                   delConsumed, delLastSeq, delLastAt, delLastSess, delUnseen, delFailed, delCounted, delSeqs,
                   delStale, delEarly, delLate, delUnspent, delAckClosed, delAfterEnd, delPrior, delRefAt,
                   issuedAt>>

\* The cell's observation comes up, and drops; the next one is a new session.
Connect(c) ==
    /\ ~avail[c] /\ avail' = [avail EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<now, op, ackedOp, progOp, sess, seq, burst, msgs, lastSeq, lastAt, lastSess,
                   consumed, outcome, observed, counted, carriedSeqs, blind, unseen, dark, darkCredit, delVars>>

Lose(c) ==
    /\ avail[c] /\ sess[c] < MaxSessions
    /\ avail' = [avail EXCEPT ![c] = FALSE] /\ sess' = [sess EXCEPT ![c] = sess[c] + 1]
    /\ burst' = [burst EXCEPT ![c] = 0]
    /\ UNCHANGED <<now, op, ackedOp, progOp, seq, msgs, lastSeq, lastAt, lastSess, consumed,
                   outcome, observed, counted, carriedSeqs, blind, unseen, dark, darkCredit, delVars>>

\* The cell confirms the revision of the operation in flight. Until then the API holds
\* no status of it, its progress deadline does not run, and it holds back nothing else:
\* the cell's observation does not wait for an environment the cell has not confirmed.
\* Nothing makes the confirmation come. The time observed for the operation starts here.
\* With the delivery deadline on, an operation that failed by it takes no acknowledgement:
\* its command left the queue with the failure.
Ack(c) ==
    /\ ~Acked(c) /\ ackedOp' = [ackedOp EXCEPT ![c] = op[c]]
    /\ (DeliveryBudget > 0 /\ CheckDeliveryAckOpen) => outcome[c] = "open"
    /\ observed' = [observed EXCEPT ![c] = 0]
    /\ delAckClosed' = (delAckClosed \/ (DeliveryBudget > 0 /\ outcome[c] # "open"))
    /\ UNCHANGED <<now, avail, op, progOp, sess, seq, burst, msgs, lastSeq, lastAt, lastSess,
                   consumed, outcome, counted, carriedSeqs, blind, unseen, dark, darkCredit,
                   delConsumed, delLastSeq, delLastAt, delLastSess, delObserved, delUnseen, delFailed,
                   delCounted, delSeqs, delStale, delEarly, delLate, delUnspent, delAfterEnd, delPrior,
                   delRefAt, issuedAt>>

\* The operation ended, and the next one is recorded. The cell still holds the revision
\* of the one before, and reports it, until it confirms the next one.
NextOp(c) ==
    /\ outcome[c] # "open" /\ op[c] < MaxOps
    /\ op' = [op EXCEPT ![c] = op[c] + 1] /\ outcome' = [outcome EXCEPT ![c] = "open"]
    /\ counted' = [counted EXCEPT ![c] = 0] /\ carriedSeqs' = [carriedSeqs EXCEPT ![c] = {}]
    /\ observed' = [observed EXCEPT ![c] = 0]
    /\ delConsumed' = [delConsumed EXCEPT ![c] = 0] /\ delLastSess' = [delLastSess EXCEPT ![c] = 0]
    /\ delObserved' = [delObserved EXCEPT ![c] = 0]
    /\ delCounted' = [delCounted EXCEPT ![c] = 0] /\ delSeqs' = [delSeqs EXCEPT ![c] = {}]
    \* The command is recorded now: no report the cell took before it counts for its deadline.
    /\ issuedAt' = IF DeliveryBudget > 0 THEN [issuedAt EXCEPT ![c] = seq[c]] ELSE issuedAt
    /\ delLastSeq' = IF DeliveryBudget > 0 /\ CheckDeliveryIssue THEN [delLastSeq EXCEPT ![c] = seq[c]]
                     ELSE delLastSeq
    /\ delPrior' = IF DeliveryBudget > 0 THEN [delPrior EXCEPT ![c] = 0] ELSE delPrior
    /\ delRefAt' = IF DeliveryBudget > 0 THEN [delRefAt EXCEPT ![c] = delLastAt[c]] ELSE delRefAt
    /\ UNCHANGED <<now, avail, ackedOp, progOp, sess, seq, burst, msgs, lastSeq, lastAt, lastSess,
                   consumed, blind, unseen, dark, darkCredit, delLastAt, delUnseen, delFailed,
                   delStale, delEarly, delLate, delUnspent, delAckClosed, delAfterEnd>>

\* The cell sends a report over its session: its environment's full status ("full"),
\* nothing of it ("none"), or that it cannot observe it ("unavailable"). A report of the
\* environment names the operation whose revision the cell confirmed. The last report of
\* a session's bound carries the environment, so that the bound does not stand for a cell
\* that never reports it (H1).
Kinds == IF Unavailable THEN {"full", "none", "unavailable"} ELSE {"full", "none"}
Send(c, kind) ==
    /\ avail[c] /\ burst[c] < MaxReports
    \* Before any acknowledgement no report can carry the environment; with the delivery
    \* deadline on, such a cell sends its whole bound of reports, which is what it counts on.
    /\ (kind # "full" /\ (DeliveryBudget = 0 \/ ackedOp[c] # 0)) => burst[c] < MaxReports - 1
    /\ kind # "none" => ackedOp[c] # 0
    /\ seq' = [seq EXCEPT ![c] = seq[c] + 1] /\ burst' = [burst EXCEPT ![c] = burst[c] + 1]
    /\ msgs' = msgs \cup {[cell |-> c, seq |-> seq[c] + 1, sess |-> sess[c],
                           kind |-> kind, at |-> now, op |-> ackedOp[c]]}
    /\ UNCHANGED <<now, avail, op, ackedOp, progOp, sess, lastSeq, lastAt, lastSess, consumed,
                   outcome, observed, counted, carriedSeqs, blind, unseen, dark, darkCredit, delVars>>

\* The API takes a report; with keep, the network delivers it again later.
Current(m) ==
    /\ CheckSeq => m.seq > lastSeq[m.cell]
    /\ CheckSession => m.sess = sess[m.cell] /\ avail[m.cell]
Counts(m) ==
    /\ CheckCarried => m.kind = "full"
    /\ m.kind # "unavailable"
    /\ CheckOp => m.op = op[m.cell]
    /\ Current(m)
\* A report that the cell cannot observe the environment, of the current session.
Blinds(m) == m.kind = "unavailable" /\ m.sess = sess[m.cell] /\ avail[m.cell] /\ m.seq > lastSeq[m.cell]
\* The delivery deadline counts on any report of the cell: before the acknowledgement the
\* API holds no status of the environment, so the cell's own reports are what show it
\* observed. A report counts when newer than the last one counted for the deadline and of
\* the current session while the cell is observed; the first one after an interruption is
\* a new reference.
DeliveryCounts(m) ==
    /\ DeliveryBudget > 0
    /\ CheckDeliveryCountUnacked => ~Acked(m.cell)
    /\ CheckDeliveryCountOpen => outcome[m.cell] = "open"
    /\ CheckDeliverySeq => m.seq > delLastSeq[m.cell]
    /\ CheckDeliverySession => m.sess = sess[m.cell]
DeliveryCount(m) ==
    LET c == m.cell
        continues == delLastSess[c] = m.sess \/ (~DeliveryNewReference /\ delLastSess[c] > 0)
        credit == IF continues THEN m.at - delLastAt[c] ELSE 0
    IN \/ /\ DeliveryCounts(m)
          /\ delConsumed' = [delConsumed EXCEPT ![c] = IF DeliveryAccumulates
                                                       THEN delConsumed[c] + credit ELSE credit]
          /\ delPrior' = IF continues THEN delPrior ELSE [delPrior EXCEPT ![c] = delConsumed[c]]
          /\ delRefAt' = IF continues THEN delRefAt ELSE [delRefAt EXCEPT ![c] = m.at]
          /\ delAfterEnd' = (delAfterEnd \/ Acked(c) \/ outcome[c] # "open")
          /\ delLastSeq' = [delLastSeq EXCEPT ![c] = m.seq]
          /\ delLastAt' = [delLastAt EXCEPT ![c] = m.at]
          /\ delLastSess' = [delLastSess EXCEPT ![c] = m.sess]
          /\ delUnseen' = (delUnseen \/ (credit > 0 /\ ~avail[c]))
          /\ delCounted' = [delCounted EXCEPT ![c] = delCounted[c] + 1]
          /\ delSeqs' = [delSeqs EXCEPT ![c] = delSeqs[c] \cup {m.seq}]
          /\ delStale' = (delStale \/ m.sess # sess[c])
          /\ delEarly' = (delEarly \/ m.seq <= issuedAt[c])
          /\ UNCHANGED <<delObserved, delFailed, delLate, delUnspent, delAckClosed, issuedAt>>
       \/ /\ ~DeliveryCounts(m)
          /\ UNCHANGED delVars
Deliver(m, keep) ==
    /\ m \in msgs
    /\ msgs' = IF keep THEN msgs ELSE msgs \ {m}
    /\ LET c == m.cell
           fresh == progOp[c] # op[c]
           credit == IF fresh THEN 0
                     ELSE IF lastSess[c] = m.sess \/ ~NoRetroCredit THEN m.at - lastAt[c] ELSE 0
       IN \/ /\ Counts(m) /\ outcome[c] = "open"
             /\ consumed' = [consumed EXCEPT ![c] = (IF fresh THEN 0 ELSE consumed[c]) + credit]
             /\ progOp' = [progOp EXCEPT ![c] = op[c]]
             /\ unseen' = (unseen \/ (credit > 0 /\ ~avail[c]))
             /\ darkCredit' = (darkCredit \/ (credit > 0 /\ dark[c]))
             /\ dark' = [dark EXCEPT ![c] = FALSE]
             /\ lastSeq' = [lastSeq EXCEPT ![c] = m.seq]
             /\ lastAt' = [lastAt EXCEPT ![c] = m.at]
             /\ lastSess' = [lastSess EXCEPT ![c] = m.sess]
             /\ counted' = [counted EXCEPT ![c] = counted[c] + 1]
             /\ carriedSeqs' = [carriedSeqs EXCEPT ![c] =
                  IF m.kind = "full" THEN carriedSeqs[c] \cup {m.seq} ELSE carriedSeqs[c]]
          \/ /\ Blinds(m) /\ outcome[c] = "open"
             /\ dark' = [dark EXCEPT ![c] = TRUE]
             /\ lastSess' = IF ResetOnUnavailable THEN [lastSess EXCEPT ![c] = 0] ELSE lastSess
             /\ UNCHANGED <<consumed, progOp, unseen, darkCredit, lastSeq, lastAt, counted, carriedSeqs>>
          \/ /\ ~(Counts(m) /\ outcome[c] = "open") /\ ~(Blinds(m) /\ outcome[c] = "open")
             /\ UNCHANGED <<consumed, progOp, unseen, darkCredit, dark, lastSeq, lastAt, lastSess,
                            counted, carriedSeqs>>
    /\ DeliveryCount(m)
    /\ UNCHANGED <<now, avail, op, ackedOp, sess, seq, burst, outcome, observed, blind>>

\* A decision about an environment needs its cell observed and, in that session, a counted
\* report that carried the environment: an environment confirmed but not yet reported
\* in the session is not decided, and it holds back no other environment.
EnvObserved(c) == Acked(c) /\ lastSess[c] = sess[c] /\ progOp[c] = op[c] /\ ~dark[c]
Decidable(c) ==
    /\ IF PerCell THEN avail[c] ELSE \A d \in Cells : avail[d]
    /\ CheckEnvObserved => Acked(c) /\ lastSess[c] = sess[c]
    /\ CheckOpDecidable => progOp[c] = op[c]

\* The deadline runs out: the operation fails.
Fail(c) ==
    /\ outcome[c] = "open" /\ ConsumedNow(c) >= Budget
    /\ CheckObserved => Decidable(c)
    /\ outcome' = [outcome EXCEPT ![c] = "failed"]
    /\ blind' = (blind \/ ~avail[c] \/ ~EnvObserved(c))
    /\ UNCHANGED <<now, avail, op, ackedOp, progOp, sess, seq, burst, msgs, lastSeq, lastAt,
                   lastSess, consumed, observed, counted, carriedSeqs, unseen, dark, darkCredit, delVars>>

\* A report of the current session showed the components Ready: the operation settles.
Settle(c) ==
    /\ outcome[c] = "open" /\ lastSess[c] > 0
    /\ CheckObserved => Decidable(c)
    /\ outcome' = [outcome EXCEPT ![c] = "settled"]
    /\ blind' = (blind \/ ~avail[c] \/ ~EnvObserved(c))
    /\ UNCHANGED <<now, avail, op, ackedOp, progOp, sess, seq, burst, msgs, lastSeq, lastAt,
                   lastSess, consumed, observed, counted, carriedSeqs, unseen, dark, darkCredit, delVars>>

\* The delivery deadline runs out before the acknowledgement: the operation fails, only
\* while the cell is observed and has a report counted for the deadline in the session.
FailDelivery(c) ==
    /\ DeliveryBudget > 0 /\ outcome[c] = "open"
    /\ CheckDeliverySpent => delConsumed[c] >= DeliveryBudget
    /\ CheckDeliveryUnacked => IF CheckDeliveryCurrentOp THEN ~Acked(c) ELSE ackedOp[c] = 0
    /\ CheckDeliveryObserved => (IF PerCell THEN avail[c] ELSE \A d \in Cells : avail[d]) /\ delLastSess[c] = sess[c]
    /\ outcome' = [outcome EXCEPT ![c] = "failed"]
    /\ blind' = (blind \/ ~avail[c] \/ delLastSess[c] # sess[c])
    /\ delFailed' = TRUE
    /\ delLate' = (delLate \/ Acked(c))
    /\ delUnspent' = (delUnspent \/ delConsumed[c] < DeliveryBudget)
    /\ UNCHANGED <<now, avail, op, ackedOp, progOp, sess, seq, burst, msgs, lastSeq, lastAt,
                   lastSess, consumed, observed, counted, carriedSeqs, unseen, dark, darkCredit,
                   delConsumed, delLastSeq, delLastAt, delLastSess, delObserved, delUnseen, delCounted, delSeqs,
                   delStale, delEarly, delAckClosed, delAfterEnd, delPrior, delRefAt, issuedAt>>

Next ==
    \/ Tick
    \/ \E c \in Cells : \/ Connect(c) \/ Lose(c) \/ Ack(c) \/ NextOp(c) \/ Fail(c) \/ Settle(c)
                        \/ FailDelivery(c)
                        \/ \E k \in Kinds : Send(c, k)
    \/ \E m \in msgs, keep \in (IF Redeliver THEN BOOLEAN ELSE {FALSE}) : Deliver(m, keep)

SafetySpec == Init /\ [][Next]_vars

\* A cell that is up sends a report that carries its environment, the network delivers
\* it, and the environment of a cell that stays up settles (H1). Nothing makes a cell
\* come up: a cell may stay down for ever.
Report == [cell : Cells, seq : 1..(MaxReports * MaxSessions), sess : 1..MaxSessions,
           kind : Kinds, at : 0..MaxTicks, op : 0..MaxOps]
Fairness ==
    /\ \A c \in Cells : WF_vars(Send(c, "full")) /\ WF_vars(Settle(c)) /\ WF_vars(FailDelivery(c))
    /\ \A m \in Report : WF_vars(Deliver(m, FALSE))
LiveSpec == SafetySpec /\ Fairness

----------------------------------------------------------------------------------
\* A deadline consumes only time observed for its operation, since the cell confirmed it.
ConsumedOnlyObservedTime == \A c \in Cells : ConsumedNow(c) <= observed[c]
\* No time is credited across a report that said the environment could not be observed.
NoCreditAcrossUnavailable == ~darkCredit
\* Each counted report is a distinct report that carries the environment.
CountedOnlyCarryingReports == \A c \in Cells : counted[c] <= Cardinality(carriedSeqs[c])
\* No terminal decision about an environment whose cell is unknown, or that its cell
\* has not reported in the current session.
NoDecisionWhileUnknown == ~blind
\* No deadline runs while its cell is unknown.
NoConsumptionWhileUnknown == ~unseen
\* The delivery deadline consumes only time the cell was observed before the ACK, and
\* none while the cell was unknown.
DeliveryConsumedOnlyObservedTime == \A c \in Cells : delConsumed[c] <= delObserved[c]
NoDeliveryConsumptionWhileUnknown == ~delUnseen
\* Each report counted for the delivery deadline is a distinct report.
DeliveryCountedOnce == \A c \in Cells : delCounted[c] <= Cardinality(delSeqs[c])
\* Only reports of the cell's current session, taken after the operation's command was
\* recorded, count for its delivery deadline.
DeliveryCountsOnlyCurrentReports == ~delStale /\ ~delEarly
\* No delivery failure of an operation the cell acknowledged.
NoDeliveryFailureAfterAck == ~delLate
\* No delivery failure before the deadline is spent.
NoDeliveryFailureBeforeBudget == ~delUnspent
\* What the deadline consumed is exactly the time between the reports counted in each
\* reference: nothing lost, nothing added.
DeliveryConsumedExactly == \A c \in Cells : delConsumed[c] = delPrior[c] + (delLastAt[c] - delRefAt[c])
\* Nothing counts for the deadline once the operation ended or the cell acknowledged it.
NoDeliveryCountAfterEnd == ~delAfterEnd
\* An operation the delivery deadline failed takes no acknowledgement: its command left
\* the queue with the failure.
NoAckAfterDeliveryFailure == ~delAckClosed
\* Whenever the operation in flight is open, not acknowledged, observed in the session of
\* its last counted report and has its delivery deadline spent, the failure can be taken.
\* It holds for each operation in turn, which the liveness check, bounded to one, does not.
DeliveryFailureEnabled == \A c \in Cells :
    (DeliveryBudget > 0 /\ outcome[c] = "open" /\ ~Acked(c) /\ delConsumed[c] >= DeliveryBudget
     /\ avail[c] /\ delLastSess[c] = sess[c]) => ENABLED FailDelivery(c)
\* A cell that stays observed, with its delivery deadline spent before the acknowledgement,
\* gets its operation failed, whatever the other cells do.
DeliveryIndependent == \A c \in Cells :
    <>[](avail[c] /\ outcome[c] = "open" /\ ~Acked(c) /\ delConsumed[c] >= DeliveryBudget
         /\ delLastSess[c] = sess[c]) => <>(outcome[c] # "open")
\* Not a property of the protocol: violated when a delivery failure is reachable, so that a
\* pass of the delivery checks is not vacuous.
NoDeliveryFailure == ~delFailed

\* A cell that stays up gets its confirmed environment decided, whatever the other cells
\* do, and whether or not their environments were confirmed.
Independent == \A c \in Cells : <>[](avail[c] /\ Acked(c)) => <>(outcome[c] # "open")

\* The cells are interchangeable: a safety check on two cells explores one of each pair
\* of states that differ only by the cells' names. Not used by the liveness checks.
CellSymmetry == Permutations(Cells)

TypeOK ==
    /\ now \in 0..MaxTicks
    /\ avail \in [Cells -> BOOLEAN] /\ sess \in [Cells -> 1..MaxSessions]
    /\ op \in [Cells -> 1..MaxOps] /\ ackedOp \in [Cells -> 0..MaxOps] /\ progOp \in [Cells -> 0..MaxOps]
    /\ dark \in [Cells -> BOOLEAN] /\ darkCredit \in BOOLEAN
    /\ burst \in [Cells -> 0..MaxReports]
    /\ outcome \in [Cells -> {"open", "failed", "settled"}]
    /\ blind \in BOOLEAN /\ unseen \in BOOLEAN
    /\ delUnspent \in BOOLEAN /\ delAckClosed \in BOOLEAN /\ delAfterEnd \in BOOLEAN
=================================================================================
