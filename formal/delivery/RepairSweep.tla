------------------------------ MODULE RepairSweep ------------------------------
(*
 The delivery repair sweep (plan section 4.5, slice 7 of #1094). The outbox hands a
 cell the command of its environment's newest revision once, and counts it delivered
 from the cell's read-back. Two things can undo a delivery after the acknowledgement:
 the cell loses the EnvironmentRelease (a restore of the cell, a deleted namespace), or
 the release is created again under another UID. Nothing in the outbox then hands the
 revision out again. The sweep does: it issues the apply command of the environment's
 current key again, and only that key.

 One environment, placed in one cell at a time; a move takes it to another cell at a
 higher epoch. The cell's release holds a key (epoch, revision) and a UID. The API holds
 the commands, what the cell acknowledged (the key and the UID it read back), and the
 cell's latest report: a status naming the release's UID, or "the release is missing".

 Failure model:
   - an agent can write any command ever issued, at any time, more than once: a
     deposed agent with an old claim. Only the current claim, a pending command, is
     acknowledged. The cell's admission refuses a key that is not
     newer than the release it replaces; with no release there, it admits anything;
   - the cell may lose its release, or get it again under a new UID, up to MaxLosses
     times;
   - an operation can end failed with no compensation (#1464), and an agent can fail or
     block a command for good (a digest it cannot match, an epoch the cell does not
     authorize);
   - any actor stops between any two steps. A report is the cell's state at the moment
     it was read, and it reaches the API after any number of other steps.

 The sweep's rules, each behind a Check constant whose mutant clears it:
   - CheckRepairKey: it redelivers the key the environment holds now, and only when the
     newest command of that key was acknowledged, not whatever the cell acknowledged
     last, which can be older;
   - CheckRepairAtomic: it reads the environment and issues the command in one
     transaction under the environment's lock, so a deploy cannot slip in between;
   - CheckRepairSameRevision: it issues the existing revision again and never appends a
     new one, which would start a second operation beside the one in flight;
   - CheckRepairSkipsEnded: it redelivers only the revision of an operation that
     succeeded: never one that ended failed, whose content must not run (that is the
     compensation's job, #1464), and never one in flight, which a failure could end
     while the redelivered command still waits;
   - CheckRepairMarker: a report of a missing release triggers one redelivery at most.

 Not modeled: time, the certification and the decision (ActivationDecision.tla), the
 cell's children (DeliveryProtocol.tla). The decision is abstracted as Succeed and Fail.
*)
EXTENDS Integers, Sequences, FiniteSets, TLC

CONSTANTS
    Cells,
    MaxRev,        \* bound on revisions
    MaxEpoch,      \* bound on epochs (moves)
    MaxLosses,     \* bound on releases lost or created again under a new UID
    MaxCmds,       \* bound on commands issued
    MaxReports,    \* bound on the reports per cell that repeat what the reporter read last
    CheckRepair,   \* the sweep runs at all
    CheckRepairKey,
    CheckRepairAtomic,
    CheckRepairSameRevision,
    CheckRepairSkipsEnded,
    CheckRepairMarker

None == "none"
NoKey == [epoch |-> 0, rev |-> 0]
Newer(a, b) == a.epoch > b.epoch \/ (a.epoch = b.epoch /\ a.rev > b.rev)
KeyOf(x) == [epoch |-> x.epoch, rev |-> x.rev]
NoRel == [exists |-> FALSE, epoch |-> 0, rev |-> 0, uid |-> 0]

VARIABLES
    env,       \* API: [epoch, rev, cell, op]; op of the newest revision: inflight, succeeded, failed
    cmds,      \* API: every command, <<[cell, epoch, rev, state, repair]>>
    acked,     \* API: per cell, [epoch, rev, uid] the cell confirmed holding
    report,    \* API: per cell, latest report [seq, missing, uid]
    sentReport,\* network: per cell, the newest report read and not yet received
    repaired,  \* API: per cell, seq of the last missing report a repair consumed
    readKey,   \* sweep: key it read outside the lock (mutant of CheckRepairAtomic only)
    rel,       \* cell: the EnvironmentRelease
    nextUid,   \* cell: next UID the API server hands out
    losses,    \* environment: releases lost or created again so far
    seqs,      \* cell: reports sent so far
    lastRead,  \* cell: what the reporter read last, without its seq, or Unread
    repairs    \* ghost: each repair, with what held when it was issued

vars == <<lastRead, env, cmds, acked, report, sentReport, repaired, readKey, rel, nextUid, losses,
          seqs, repairs>>

EnvKey == KeyOf(env)
Pending(c) == {i \in 1..Len(cmds) : cmds[i].cell = c /\ cmds[i].state = "pending"}
Idle == env.op # "inflight"
NoAck == [epoch |-> 0, rev |-> 0, uid |-> 0]
NoReport == [seq |-> 0, missing |-> FALSE, uid |-> 0, key |-> NoKey]
\* What the reporter read last once the release changed since: it equals no report it
\* reads, even when the release changed back to what was read before (written, then
\* lost again), since a release present has a UID of 1 or more and a missing one reads
\* missing.
Unread == NoReport

Init ==
    /\ \E c \in Cells :
         /\ env = [epoch |-> 1, rev |-> 1, cell |-> c, op |-> "inflight"]
         /\ cmds = <<[cell |-> c, epoch |-> 1, rev |-> 1, state |-> "pending", repair |-> FALSE]>>
    /\ acked = [c \in Cells |-> NoAck]
    /\ report = [c \in Cells |-> NoReport]
    /\ sentReport = [c \in Cells |-> NoReport]
    /\ repaired = [c \in Cells |-> 0]
    /\ readKey = NoKey
    /\ rel = [c \in Cells |-> NoRel]
    /\ nextUid = 1
    /\ losses = 0
    /\ seqs = [c \in Cells |-> 0]
    /\ lastRead = [c \in Cells |-> [seq |-> 0, missing |-> TRUE, uid |-> 0, key |-> NoKey]]
    /\ repairs = {}

\* Issue cmd and supersede every pending command of the cell below it, as
\* delivery_append_revision does; the one-pending index holds the rest.
Issue(c, k, isRepair) ==
    cmds' = [i \in 1..Len(cmds) |->
               IF cmds[i].cell = c /\ cmds[i].state = "pending" /\ Newer(k, KeyOf(cmds[i]))
               THEN [cmds[i] EXCEPT !.state = "superseded"] ELSE cmds[i]]
            \o <<[cell |-> c, epoch |-> k.epoch, rev |-> k.rev, state |-> "pending",
                  repair |-> isRepair]>>

-----------------------------------------------------------------------------
(* API. *)

Deploy ==
    /\ Idle /\ env.rev < MaxRev /\ Len(cmds) < MaxCmds
    /\ LET k == [epoch |-> env.epoch, rev |-> env.rev + 1]
       IN /\ env' = [env EXCEPT !.rev = k.rev, !.op = "inflight"]
          /\ Issue(env.cell, k, FALSE)
    /\ UNCHANGED <<lastRead, acked, report, sentReport, repaired, readKey, rel, nextUid, losses, seqs, repairs>>

Move ==
    /\ Idle /\ env.op = "succeeded" /\ env.rev < MaxRev /\ env.epoch < MaxEpoch
    /\ Len(cmds) < MaxCmds
    /\ \E c \in Cells \ {env.cell} :
         LET k == [epoch |-> env.epoch + 1, rev |-> env.rev + 1]
         IN /\ env' = [epoch |-> k.epoch, rev |-> k.rev, cell |-> c, op |-> "inflight"]
            /\ Issue(c, k, FALSE)
    /\ UNCHANGED <<lastRead, acked, report, sentReport, repaired, readKey, rel, nextUid, losses, seqs, repairs>>

\* The decision, abstracted: an operation whose revision the cell acknowledged
\* succeeds; any operation can fail, with no compensation.
Succeed ==
    /\ env.op = "inflight"
    /\ KeyOf(acked[env.cell]) = EnvKey
    /\ env' = [env EXCEPT !.op = "succeeded"]
    /\ UNCHANGED <<lastRead, cmds, acked, report, sentReport, repaired, readKey, rel, nextUid, losses,
                   seqs, repairs>>

Fail ==
    /\ env.op = "inflight"
    /\ env' = [env EXCEPT !.op = "failed"]
    /\ UNCHANGED <<lastRead, cmds, acked, report, sentReport, repaired, readKey, rel, nextUid, losses,
                   seqs, repairs>>

\* An acknowledgement: the claim is still the current one and the read-back holds the
\* command's key. A UID other than the one acknowledged before replaces it, and the
\* status of the old UID goes (delivery_acknowledge_command).
Ack(i) ==
    LET cmd == cmds[i]
        c == cmd.cell
    IN /\ cmd.state = "pending"
       /\ rel[c].exists /\ KeyOf(rel[c]) = KeyOf(cmd)
       /\ cmds' = [cmds EXCEPT ![i].state = "acked"]
       /\ acked' = [acked EXCEPT ![c] = [epoch |-> cmd.epoch, rev |-> cmd.rev, uid |-> rel[c].uid]]
       /\ report' = [report EXCEPT ![c].uid = IF @ = rel[c].uid THEN @ ELSE 0]
       /\ UNCHANGED <<lastRead, env, sentReport, repaired, readKey, rel, nextUid, losses, seqs,
                      repairs>>

\* The agent gives a command up for good: failed or blocked.
GiveUp(i) ==
    /\ cmds[i].state = "pending"
    /\ \E s \in {"failed", "blocked"} : cmds' = [cmds EXCEPT ![i].state = s]
    /\ UNCHANGED <<lastRead, env, acked, report, sentReport, repaired, readKey, rel, nextUid, losses,
                   seqs, repairs>>

\* The newest report read reaches the API; an older one than the API holds is dropped.
Receive(c) ==
    /\ sentReport[c] # NoReport
    /\ report' = [report EXCEPT ![c] = IF sentReport[c].seq > @.seq THEN sentReport[c] ELSE @]
    /\ sentReport' = [sentReport EXCEPT ![c] = NoReport]
    /\ UNCHANGED <<lastRead, env, cmds, acked, repaired, readKey, rel, nextUid, losses, seqs, repairs>>

-----------------------------------------------------------------------------
(* The sweep. *)

\* What would trigger a repair of cell c: the cell reports the release missing in a
\* report no repair consumed yet, or a status of another UID than the one acknowledged.
Missing(c) == report[c].missing /\ (CheckRepairMarker => report[c].seq > repaired[c])
\* The API takes a status only for the key the cell acknowledged (delivery_report_status
\* answers stale for another key), so a release of another key never diverges.
Diverged(c) == ~report[c].missing /\ report[c].uid # 0 /\ report[c].uid # acked[c].uid
               /\ report[c].key = KeyOf(acked[c])
Triggered(c) == Missing(c) \/ Diverged(c)

\* The key the sweep redelivers.
RepairKey(c) == IF CheckRepairKey THEN EnvKey ELSE KeyOf(acked[c])

\* The newest command of the current key in cell c, as delivery_repair_environment reads
\* it (the highest redelivery number), or 0 when there is none.
NewestAtKey(c) ==
    LET is == {i \in 1..Len(cmds) : cmds[i].cell = c /\ KeyOf(cmds[i]) = EnvKey}
    IN IF is = {} THEN 0 ELSE CHOOSE i \in is : \A j \in is : j <= i

\* The guard, read under the environment's lock: the environment's cell, no pending
\* command, the newest command of the current key acknowledged, the cell acknowledged
\* the current key, and the revision's operation succeeded.
RepairGuard(c, k) ==
    /\ c = env.cell /\ Pending(c) = {} /\ Triggered(c)
    /\ k # NoKey
    /\ IF CheckRepairKey
       \* A command given up for good needs a new revision: the sweep only reports it.
       THEN /\ NewestAtKey(c) # 0 /\ cmds[NewestAtKey(c)].state = "acked"
            /\ KeyOf(acked[c]) = EnvKey
       \* Mutant: whatever the cell acknowledged last is what it gets again.
       ELSE TRUE
    \* Only once the operation succeeded: one in flight is the deadlines' to end, and the
    \* content of one that failed must not run again.
    /\ (CheckRepairSkipsEnded => env.op = "succeeded")

IssueRepair(c, k) ==
    /\ Len(cmds) < MaxCmds
    /\ IF CheckRepairSameRevision
       THEN /\ Issue(c, k, TRUE) /\ UNCHANGED env
            /\ repairs' = repairs \cup {[n |-> Len(cmds) + 1, key |-> k, envKey |-> EnvKey, op |-> env.op,
                                         cell |-> c, seq |-> report[c].seq,
                                         missing |-> report[c].missing, newRev |-> FALSE]}
       ELSE LET nk == [epoch |-> env.epoch, rev |-> env.rev + 1]
            IN /\ env.rev < MaxRev
               /\ env' = [env EXCEPT !.rev = nk.rev]
               /\ Issue(c, nk, TRUE)
               /\ repairs' = repairs \cup {[n |-> Len(cmds) + 1, key |-> nk, envKey |-> EnvKey, op |-> env.op,
                                            cell |-> c, seq |-> report[c].seq,
                                            missing |-> report[c].missing, newRev |-> TRUE]}
    /\ repaired' = [repaired EXCEPT ![c] = IF report[c].missing THEN report[c].seq ELSE @]

\* One transaction under the lock.
Repair(c) ==
    /\ CheckRepair /\ CheckRepairAtomic
    /\ RepairGuard(c, RepairKey(c))
    /\ IssueRepair(c, RepairKey(c))
    /\ UNCHANGED <<lastRead, acked, report, sentReport, readKey, rel, nextUid, losses, seqs>>

\* Mutant of CheckRepairAtomic: the guard and the key are read in one step, the
\* command is issued in a later one with what was read.
RepairRead(c) ==
    /\ CheckRepair /\ ~CheckRepairAtomic /\ readKey = NoKey
    /\ RepairGuard(c, RepairKey(c))
    /\ readKey' = RepairKey(c)
    /\ UNCHANGED <<lastRead, env, cmds, acked, report, sentReport, repaired, rel, nextUid, losses, seqs, repairs>>

RepairIssue(c) ==
    /\ CheckRepair /\ ~CheckRepairAtomic /\ readKey # NoKey /\ c = env.cell
    /\ IssueRepair(c, readKey)
    /\ readKey' = NoKey
    /\ UNCHANGED <<lastRead, acked, report, sentReport, rel, nextUid, losses, seqs>>

-----------------------------------------------------------------------------
(* Agents and the cell. *)

\* Any agent writes any command ever issued, the current one or one a newer command
\* superseded. The admission refuses a key not newer than the release it replaces.
Write(i) ==
    LET cmd == cmds[i]
        c == cmd.cell
    IN /\ IF rel[c].exists
          THEN /\ Newer(KeyOf(cmd), KeyOf(rel[c]))
               /\ rel' = [rel EXCEPT ![c].epoch = cmd.epoch, ![c].rev = cmd.rev]
               /\ UNCHANGED nextUid
          ELSE /\ rel' = [rel EXCEPT ![c] = [exists |-> TRUE, epoch |-> cmd.epoch,
                                             rev |-> cmd.rev, uid |-> nextUid]]
               /\ nextUid' = nextUid + 1
       /\ lastRead' = [lastRead EXCEPT ![c] = Unread]
       /\ UNCHANGED <<env, cmds, acked, report, sentReport, repaired, readKey, losses, seqs,
                      repairs>>

\* What the cell's reporter reads of the release, as a report with no seq yet.
Read(c) ==
    IF rel[c].exists
    THEN [seq |-> 0, missing |-> FALSE, uid |-> rel[c].uid, key |-> KeyOf(rel[c])]
    ELSE [seq |-> 0, missing |-> TRUE, uid |-> 0, key |-> NoKey]

\* The cell's reporter reads the release and sends what it read. A report not received
\* yet is replaced by the newer one, as the API would drop it on arrival. The reporter
\* runs forever; the model bounds the reports that repeat what it read last, never the
\* first one after the release changed, so the bound cannot hide a state the API never
\* hears of. The changes of the release are bounded by the keys and the losses.
Report(c) ==
    /\ seqs[c] < MaxReports \/ Read(c) # lastRead[c]
    /\ seqs' = [seqs EXCEPT ![c] = @ + 1]
    /\ lastRead' = [lastRead EXCEPT ![c] = Read(c)]
    /\ sentReport' = [sentReport EXCEPT ![c] = [Read(c) EXCEPT !.seq = seqs[c] + 1]]
    /\ UNCHANGED <<env, cmds, acked, report, repaired, readKey, rel, nextUid, losses, repairs>>

\* The release is lost, or deleted and created again under a new UID with the same spec.
\* A loss changes what the reporter reads, so it always leaves a report to send.
Lose(c) ==
    /\ rel[c].exists /\ losses < MaxLosses
    /\ losses' = losses + 1
    /\ \/ /\ rel' = [rel EXCEPT ![c] = NoRel] /\ UNCHANGED nextUid
       \/ /\ rel' = [rel EXCEPT ![c].uid = nextUid] /\ nextUid' = nextUid + 1
    /\ lastRead' = [lastRead EXCEPT ![c] = Unread]
    /\ UNCHANGED <<env, cmds, acked, report, sentReport, repaired, readKey, seqs,
                   repairs>>

-----------------------------------------------------------------------------
Next ==
    \/ Deploy \/ Move \/ Succeed \/ Fail
    \/ \E i \in 1..Len(cmds) : Ack(i) \/ GiveUp(i) \/ Write(i)
    \/ \E c \in Cells : Repair(c) \/ RepairRead(c) \/ RepairIssue(c) \/ Report(c) \/ Receive(c) \/ Lose(c)

Spec == Init /\ [][Next]_vars

\* Fair actors: the agent claims, writes and acknowledges the current command, the
\* reporter reports, the decision ends the operation, and the sweep repairs. Losses,
\* failures, deploys and moves are not fair.
CurrentWrite(c) ==
    \E i \in Pending(c) : Write(i)
Fairness ==
    /\ WF_vars(Succeed)
    /\ \A c \in Cells :
         /\ WF_vars(CurrentWrite(c))
         /\ WF_vars(\E i \in Pending(c) : Ack(i))
         /\ WF_vars(Report(c)) /\ WF_vars(Receive(c))
         /\ WF_vars(Repair(c))
LiveSpec == Spec /\ Fairness

-----------------------------------------------------------------------------
(* Properties. *)

\* A repair redelivers the key the environment held when it was issued, never an
\* older epoch or revision.
RepairOnlyCurrentKey == \A r \in repairs : r.newRev \/ r.key = r.envKey

\* A repair never appends a revision: it starts no operation of its own.
RepairKeepsRevisions == \A r \in repairs : ~r.newRev

\* A repair redelivers only the revision of an operation that succeeded: never one that
\* ended failed, never one in flight.
RedeliverOnlySucceeded == \A r \in repairs : r.op = "succeeded"

\* Once the operation succeeded, what the cell acknowledged is the current key: the
\* repair's key check adds nothing to the operation check, unless that one goes.
AckedIsCurrentOnceSucceeded == env.op = "succeeded" => KeyOf(acked[env.cell]) = EnvKey

\* One report of a missing release triggers one redelivery at most.
RepairOncePerReport ==
    \A r1, r2 \in repairs :
        (r1.missing /\ r2.missing /\ r1.cell = r2.cell /\ r1.seq = r2.seq) => r1 = r2

\* The outbox never holds two pending commands of one cell (uq_delivery_commands_pending).
OnePending == \A c \in Cells : Cardinality(Pending(c)) <= 1

\* Once losses stop, the environment's cell holds its current key again under the UID
\* it acknowledged, unless its operation failed or its command was given up: those
\* need a new revision or a compensation, and the sweep only reports them.
GivenUp == \E i \in 1..Len(cmds) :
               cmds[i].cell = env.cell /\ KeyOf(cmds[i]) = EnvKey
               /\ cmds[i].state \in {"failed", "blocked"}
Healthy ==
    /\ rel[env.cell].exists /\ KeyOf(rel[env.cell]) = EnvKey
    /\ KeyOf(acked[env.cell]) = EnvKey /\ acked[env.cell].uid = rel[env.cell].uid
\* A deposed agent that writes an older key into a cell whose release was lost leaves a
\* release the API takes no status of and that is not missing: the sweep has no trigger
\* for it (#1794); the next revision fixes it.
OlderKeyHeld == rel[env.cell].exists /\ Newer(EnvKey, KeyOf(rel[env.cell]))
Repaired == <>[](Healthy \/ env.op = "failed" \/ GivenUp \/ OlderKeyHeld)

\* The liveness bounds are not what ends a behavior: no behavior runs out of commands.
CommandsWithinBound == Len(cmds) < MaxCmds

TypeOK ==
    /\ env.rev \in 1..MaxRev /\ env.epoch \in 1..MaxEpoch /\ env.cell \in Cells
    /\ env.op \in {"inflight", "succeeded", "failed"}
    /\ Len(cmds) <= MaxCmds
    /\ \A c \in Cells : rel[c].exists => rel[c].uid \in 1..nextUid
=============================================================================
