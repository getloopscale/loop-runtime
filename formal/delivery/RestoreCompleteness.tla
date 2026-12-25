------------------------- MODULE RestoreCompleteness -------------------------
(***************************************************************************)
(* Hypothesis H1 of RestoreRecovery.tla (phase 8 of #1062, #1309): after  *)
(* a total loss, the restore knows whether its replay reached every       *)
(* confirmed commit.                                                      *)
(*                                                                         *)
(* The primary commits WAL positions 1, 2, ... on the synchronous quorum.  *)
(* A commit is confirmed (answered to the user, claimable by a cell) once *)
(* the API reads, after it, a flush position at or below the bound: the   *)
(* bound says "the primary may confirm up to here", and the writer puts   *)
(* it to a versioned S3 object, under Object Lock in compliance mode,     *)
(* before any commit past the old bound is confirmed. A PUT may land late *)
(* and write a lower bound again. The archiver copies positions in order  *)
(* and may lose one (a gap). Total loss ends the primary, its replicas and *)
(* every write. The restore replays the archive up to the first missing   *)
(* position and decides complete or RecoveryRequired.                     *)
(*                                                                         *)
(* Guards, each removable for a mutant:                                    *)
(* - CheckBoundAhead: confirm only at or below the bound. Off, the writer *)
(*   puts the position it confirmed, after confirming (a periodic         *)
(*   checkpoint).                                                         *)
(* - CheckAllVersions: the mark is the highest of every version. Off, the *)
(*   latest version.                                                      *)
(*                                                                         *)
(* No gap check: a lost segment at or below the bound stops the replay    *)
(* below it, which the bound already refuses, and a lost segment above it *)
(* holds no confirmed commit. A gap check was a mutant here and TLC found  *)
(* nothing without it, so the restore does not refuse a gap above the    *)
(* bound (witness CompleteDespiteGapUnreached).                           *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS MaxPos, Step, CheckBoundAhead, CheckAllVersions

VARIABLES
    flushed,     \* highest position committed on the quorum
    confirmed,   \* highest position confirmed
    versions,    \* every version of the bound object, oldest first
    archived,    \* the positions in the archive
    cursor,      \* the archiver's next position minus one
    gaps,        \* how many positions the archiver lost
    lost,        \* the total loss happened
    decision,    \* "none", "complete" or "required"
    replayEnd    \* where the restore's replay ended

vars == <<flushed, confirmed, versions, archived, cursor, gaps, lost, decision, replayEnd>>

Max(S) == CHOOSE m \in S : \A x \in S : x <= m
Values == {versions[i] : i \in DOMAIN versions}
Bound == IF versions = <<>> THEN 0 ELSE Max(Values)

Init ==
    /\ flushed = 0 /\ confirmed = 0 /\ versions = <<>>
    /\ archived = {} /\ cursor = 0 /\ gaps = 0
    /\ lost = FALSE /\ decision = "none" /\ replayEnd = 0

Commit ==
    /\ ~lost /\ flushed < MaxPos
    /\ flushed' = flushed + 1
    /\ UNCHANGED <<confirmed, versions, archived, cursor, gaps, lost, decision, replayEnd>>

\* The API confirms the next commit. The flush position it reads after the
\* commit is at least that commit's.
Confirm ==
    /\ ~lost /\ confirmed < flushed
    /\ CheckBoundAhead => flushed <= Bound
    /\ confirmed' = confirmed + 1
    /\ UNCHANGED <<flushed, versions, archived, cursor, gaps, lost, decision, replayEnd>>

\* The writer puts the next bound: ahead of the flush position, or, without
\* the guard, the position confirmed so far.
WriteBound ==
    /\ ~lost
    /\ LET b == IF CheckBoundAhead THEN flushed + Step ELSE confirmed
       IN /\ b > Bound
          /\ versions' = Append(versions, b)
    /\ UNCHANGED <<flushed, confirmed, archived, cursor, gaps, lost, decision, replayEnd>>

\* A PUT that waited lands after a newer one, and writes an older bound again.
LatePut ==
    /\ ~lost /\ Len(versions) < 4
    /\ \E v \in Values : v < Bound /\ versions' = Append(versions, v)
    /\ UNCHANGED <<flushed, confirmed, archived, cursor, gaps, lost, decision, replayEnd>>

Archive ==
    /\ ~lost /\ cursor < flushed
    /\ cursor' = cursor + 1 /\ archived' = archived \cup {cursor + 1}
    /\ UNCHANGED <<flushed, confirmed, versions, gaps, lost, decision, replayEnd>>

LoseSegment ==
    /\ ~lost /\ cursor < flushed /\ gaps = 0
    /\ cursor' = cursor + 1 /\ gaps' = 1
    /\ UNCHANGED <<flushed, confirmed, versions, archived, lost, decision, replayEnd>>

TotalLoss ==
    /\ ~lost /\ lost' = TRUE
    /\ UNCHANGED <<flushed, confirmed, versions, archived, cursor, gaps, decision, replayEnd>>

\* The replay stops at the first position the archive lacks.
Contiguous == {p \in 0..MaxPos : \A q \in 1..p : q \in archived}

Restore ==
    /\ lost /\ decision = "none"
    /\ LET end  == Max(Contiguous)
           mark == IF CheckAllVersions THEN Bound
                   ELSE IF versions = <<>> THEN 0 ELSE versions[Len(versions)]
           complete == versions # <<>> /\ end >= mark
       IN /\ replayEnd' = end
          /\ decision' = IF complete THEN "complete" ELSE "required"
    /\ UNCHANGED <<flushed, confirmed, versions, archived, cursor, gaps, lost>>

Next == Commit \/ Confirm \/ WriteBound \/ LatePut \/ Archive \/ LoseSegment \/ TotalLoss \/ Restore

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
TypeOK ==
    /\ flushed \in 0..MaxPos /\ confirmed \in 0..flushed
    /\ cursor \in 0..flushed /\ archived \subseteq 1..cursor /\ gaps \in 0..1
    /\ lost \in BOOLEAN /\ decision \in {"none", "complete", "required"}
    /\ replayEnd \in 0..MaxPos

\* H1: a complete history holds every confirmed commit.
CompleteHoldsConfirmed == decision = "complete" => confirmed <= replayEnd

\* Witnesses, which the safe model must violate: it reaches a complete restore
\* after confirming something, and a restore that requires recovery after a gap.
CompleteAfterConfirmingUnreached == ~(decision = "complete" /\ confirmed > 0)
RequiredAfterGapUnreached == ~(decision = "required" /\ gaps = 1)
\* A gap above the bound ends complete: the bound alone decides.
CompleteDespiteGapUnreached == ~(decision = "complete" /\ gaps = 1)
=============================================================================
