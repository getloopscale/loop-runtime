--------------------------- MODULE RestorePerEnvironment ---------------------------
(***************************************************************************)
(* After a total loss of the delivery outbox's database (RDS Multi-AZ), a   *)
(* point-in-time restore replays the archive up to some commit. Each        *)
(* environment is then judged by its own cell's evidence (#1309): complete  *)
(* when the version the cell admitted is at or below the restored one, and  *)
(* RecoveryRequired when the cell is ahead of the database or cannot be     *)
(* read.                                                                    *)
(*                                                                         *)
(* log is the commit order, one environment per commit; an environment's    *)
(* version after k commits is how many of the first k are its own. Commits  *)
(* are confirmed in order and only a confirmed one is delivered. A delivery *)
(* claimed before the loss can still land on the cell after it, until the  *)
(* restore fences the cells with its generation: a fenced cell refuses      *)
(* every command of an older one. The restore reads the evidence only after *)
(* the fence.                                                               *)
(*                                                                         *)
(* Complete means the cell agrees with the restored database, not that no  *)
(* commit was lost: a command confirmed after the restored point and never *)
(* delivered is gone with the rest of the point-in-time restore's loss     *)
(* window, and the environment serves from the restored intent.            *)
(***************************************************************************)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS Envs, MaxCommits,
          CheckFence,       \* judge only after the cells are fenced
          CheckEvidence,    \* a cell that cannot be read is RecoveryRequired
          CheckRestored,    \* compare with the restored version, not the lost database's
          CheckPerEnv       \* judge each environment alone

VARIABLES log, confirmed, archived, cell, reachable, lost, restored, fenced, verdict

vars == <<log, confirmed, archived, cell, reachable, lost, restored, fenced, verdict>>

Ver(e, k) == Cardinality({i \in 1..k : log[i] = e})

\* The version the judge compares the cell with.
Against(e) == IF CheckRestored THEN Ver(e, restored) ELSE Ver(e, Len(log))

Init ==
    /\ log = <<>> /\ confirmed = 0 /\ archived = 0
    /\ cell = [e \in Envs |-> 0] /\ reachable = [e \in Envs |-> TRUE]
    /\ lost = FALSE /\ restored = -1 /\ fenced = FALSE
    /\ verdict = [e \in Envs |-> "none"]

Commit(e) ==
    /\ ~lost /\ Len(log) < MaxCommits
    /\ log' = Append(log, e)
    /\ UNCHANGED <<confirmed, archived, cell, reachable, lost, restored, fenced, verdict>>

Confirm ==
    /\ ~lost /\ confirmed < Len(log)
    /\ confirmed' = confirmed + 1
    /\ UNCHANGED <<log, archived, cell, reachable, lost, restored, fenced, verdict>>

\* The cell admits a confirmed command of its environment, up to the newest confirmed.
Deliver(e) ==
    /\ ~fenced /\ reachable[e]
    /\ cell[e] < Ver(e, confirmed)
    /\ cell' = [cell EXCEPT ![e] = Ver(e, confirmed)]
    /\ UNCHANGED <<log, confirmed, archived, reachable, lost, restored, fenced, verdict>>

Archive ==
    /\ ~lost /\ archived < Len(log)
    /\ archived' = archived + 1
    /\ UNCHANGED <<log, confirmed, cell, reachable, lost, restored, fenced, verdict>>

\* A cell nobody can read any more; what it admitted is unknown.
LoseCell(e) ==
    /\ reachable[e]
    /\ reachable' = [reachable EXCEPT ![e] = FALSE]
    /\ UNCHANGED <<log, confirmed, archived, cell, lost, restored, fenced, verdict>>

TotalLoss ==
    /\ ~lost /\ lost' = TRUE
    /\ UNCHANGED <<log, confirmed, archived, cell, reachable, restored, fenced, verdict>>

\* The point-in-time restore replays the archive up to some commit.
Restore ==
    /\ lost /\ restored = -1
    /\ \E k \in 0..archived : restored' = k
    /\ UNCHANGED <<log, confirmed, archived, cell, reachable, lost, fenced, verdict>>

Fence ==
    /\ restored >= 0 /\ ~fenced
    /\ fenced' = TRUE
    /\ UNCHANGED <<log, confirmed, archived, cell, reachable, lost, restored, verdict>>

\* A cell that cannot be read says nothing; without CheckEvidence the judge takes it as empty.
Ahead(e) == IF reachable[e] THEN cell[e] > Against(e) ELSE CheckEvidence

Judge(e) ==
    /\ restored >= 0 /\ (CheckFence => fenced) /\ verdict[e] = "none"
    /\ verdict' = [verdict EXCEPT ![e] =
                     IF (IF CheckPerEnv THEN Ahead(e) ELSE \E f \in Envs : Ahead(f))
                     THEN "required" ELSE "complete"]
    /\ UNCHANGED <<log, confirmed, archived, cell, reachable, lost, restored, fenced>>

Next == \/ \E e \in Envs : Commit(e) \/ Deliver(e) \/ LoseCell(e) \/ Judge(e)
        \/ Confirm \/ Archive \/ TotalLoss \/ Restore \/ Fence

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
TypeOK ==
    /\ Len(log) <= MaxCommits /\ confirmed \in 0..Len(log) /\ archived \in 0..Len(log)
    /\ restored \in -1..archived /\ verdict \in [Envs -> {"none", "complete", "required"}]

\* No environment is complete with its cell ahead of the restored database, now or later.
CompleteCellNotAhead ==
    \A e \in Envs : verdict[e] = "complete" => cell[e] <= Ver(e, restored)

\* An environment whose cell can be read and that had nothing confirmed past the restored
\* point is complete.
NothingConfirmedPastIsComplete ==
    \A e \in Envs :
        (verdict[e] # "none" /\ reachable[e] /\ Ver(e, confirmed) <= Ver(e, restored))
            => verdict[e] = "complete"

\* Witness, which the safe model must violate: one environment complete and another
\* RecoveryRequired after the same restore.
MixedVerdictUnreached ==
    ~(\E e, f \in Envs : verdict[e] = "complete" /\ verdict[f] = "required")
=============================================================================
