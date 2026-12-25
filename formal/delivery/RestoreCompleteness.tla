------------------------- MODULE RestoreCompleteness -------------------------
(***************************************************************************)
(* Hypothesis H1 of RestoreRecovery.tla (phase 8 of #1062, #1309): after  *)
(* a total loss, the restore knows whether its replay reached every       *)
(* confirmed commit. The claim is one way: a complete restore holds every *)
(* confirmed commit. A restore that holds them all may still require      *)
(* recovery.                                                              *)
(*                                                                         *)
(* The primary commits WAL positions 1, 2, ... on the synchronous quorum.  *)
(* A commit is confirmed (answered to the user, claimable by a cell) once *)
(* the API reads, after it, a flush position at or below the bound: a     *)
(* position the primary may confirm up to, which a writer puts to a       *)
(* versioned S3 object under Object Lock in compliance mode before any    *)
(* commit past the old bound is confirmed. Two PUTs can be in flight, and *)
(* one can land after the other.                                          *)
(*                                                                         *)
(* Retention ends in write order, as S3 counts it from each version's     *)
(* write. A noncurrent version out of retention can be deleted            *)
(* (lifecycle). The current one never is: the bucket policy denies every  *)
(* deletion but the lifecycle's, an infrastructure requirement, since     *)
(* deleting the current version would make an older one current again    *)
(* and could take the fence away.                                         *)
(*                                                                         *)
(* One timeline. Bounds on several timelines are judged in deliveryrestore *)
(* by the timelines the newest bound carries.                              *)
(*                                                                         *)
(* The archiver copies positions in order and may lose one. A total loss  *)
(* ends the primary, its standbys and the archiver, but not the API: a    *)
(* PUT in flight can still land, and the API can still confirm a commit   *)
(* it holds the answer of. The restore fences the object, lists its       *)
(* versions, replays the archive up to the first missing position and     *)
(* decides.                                                               *)
(*                                                                         *)
(* Guards, each removable for a mutant:                                    *)
(* - CheckBoundAhead: confirm only at or below the bound. Off, the writer *)
(*   puts the position it confirmed, after confirming (a periodic         *)
(*   checkpoint).                                                         *)
(* - CheckConditional: a PUT lands only on the version it read (If-Match). *)
(*   Off, a PUT that waited lands after a newer one.                      *)
(* - CheckLocked: the newest version left must still be in retention.     *)
(* - CheckFence: the restore writes a fence version (If-Match) before it  *)
(*   lists, so a PUT in flight lands before the listing or not at all,    *)
(*   and a writer that reads the fence puts nothing after it. The fence   *)
(*   is not a bound.                                                      *)
(* - CheckPrefix: the replay ends at the first missing position. Off, it  *)
(*   is taken as the highest position archived.                           *)
(*                                                                         *)
(* The mark is the newest bound left. With CheckConditional the versions  *)
(* only grow in write order, so the newest is also the highest: taking the *)
(* highest of every version instead was a mutant, and TLC found nothing   *)
(* without it.                                                            *)
(*                                                                         *)
(* No gap check: a lost segment at or below the bound stops the replay    *)
(* below it, which the bound refuses, and one above it holds no confirmed *)
(* commit (witness CompleteDespiteGapUnreached).                          *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS MaxPos, Step, MaxVersions,
          CheckBoundAhead, CheckConditional, CheckLocked, CheckFence, CheckPrefix

VARIABLES
    flushed,     \* highest position committed on the quorum
    confirmed,   \* highest position confirmed
    versions,    \* every version of the object: [val, locked, gone], in write order
    inflight,    \* PUTs in flight: [base (versions it read), val]
    archived,    \* the positions in the archive
    cursor,      \* the archiver's last position
    gaps,        \* how many positions the archiver lost
    lost,        \* the total loss happened
    fenced,      \* the restore's fence version landed
    decision,    \* "none", "complete" or "required"
    replayEnd    \* where the restore's replay ended

vars == <<flushed, confirmed, versions, inflight, archived, cursor, gaps, lost, fenced,
          decision, replayEnd>>

Max(S) == CHOOSE m \in S : \A x \in S : x <= m
Idx == DOMAIN versions
Live == {i \in Idx : ~versions[i].gone}
\* What the API knows the bound to be: the highest PUT that landed.
Durable == IF versions = <<>> THEN 0 ELSE Max({versions[i].val : i \in Idx})
Version(v, f) == [val |-> v, locked |-> TRUE, gone |-> FALSE, fence |-> f]
\* The live versions that are bounds, not the restore's fence.
Bounds == {i \in Live : ~versions[i].fence}
\* The writer reads the newest version first, and stops on a fence.
FencedObject == versions # <<>> /\ versions[Len(versions)].fence

Init ==
    /\ flushed = 0 /\ confirmed = 0 /\ versions = <<>> /\ inflight = {}
    /\ archived = {} /\ cursor = 0 /\ gaps = 0
    /\ lost = FALSE /\ fenced = FALSE /\ decision = "none" /\ replayEnd = 0

Commit ==
    /\ ~lost /\ flushed < MaxPos
    /\ flushed' = flushed + 1
    /\ UNCHANGED <<confirmed, versions, inflight, archived, cursor, gaps, lost, fenced, decision, replayEnd>>

\* The API confirms the next commit, from the answer it holds. It may do so
\* after the loss: the commit returned before it.
Confirm ==
    /\ confirmed < flushed
    /\ CheckBoundAhead => confirmed + 1 <= Durable
    /\ confirmed' = confirmed + 1
    /\ UNCHANGED <<flushed, versions, inflight, archived, cursor, gaps, lost, fenced, decision, replayEnd>>

\* The writer starts a PUT of the next bound: ahead of the flush position, or,
\* without the guard, the position confirmed so far.
StartPut ==
    /\ Cardinality(inflight) < 2 /\ Len(versions) < MaxVersions
    /\ CheckFence => ~FencedObject
    /\ LET b == IF CheckBoundAhead THEN flushed + Step ELSE confirmed
       IN /\ b > Durable
          /\ inflight' = inflight \cup {[base |-> Len(versions), val |-> b]}
    /\ UNCHANGED <<flushed, confirmed, versions, archived, cursor, gaps, lost, fenced, decision, replayEnd>>

LandPut ==
    /\ \E p \in inflight :
         /\ inflight' = inflight \ {p}
         /\ IF CheckConditional => Len(versions) = p.base
            THEN versions' = Append(versions, Version(p.val, FALSE))
            ELSE UNCHANGED versions
    /\ UNCHANGED <<flushed, confirmed, archived, cursor, gaps, lost, fenced, decision, replayEnd>>

\* Retention ends in write order.
Unlock ==
    /\ \E i \in Idx :
         /\ versions[i].locked
         /\ \A j \in Idx : j < i => ~versions[j].locked
         /\ versions' = [versions EXCEPT ![i].locked = FALSE]
    /\ UNCHANGED <<flushed, confirmed, inflight, archived, cursor, gaps, lost, fenced, decision, replayEnd>>

Delete ==
    /\ \E i \in Idx :
         /\ i < Len(versions)
         /\ ~versions[i].locked /\ ~versions[i].gone
         /\ versions' = [versions EXCEPT ![i].gone = TRUE]
    /\ UNCHANGED <<flushed, confirmed, inflight, archived, cursor, gaps, lost, fenced, decision, replayEnd>>

Archive ==
    /\ ~lost /\ cursor < flushed
    /\ cursor' = cursor + 1 /\ archived' = archived \cup {cursor + 1}
    /\ UNCHANGED <<flushed, confirmed, versions, inflight, gaps, lost, fenced, decision, replayEnd>>

LoseSegment ==
    /\ ~lost /\ cursor < flushed /\ gaps = 0
    /\ cursor' = cursor + 1 /\ gaps' = 1
    /\ UNCHANGED <<flushed, confirmed, versions, inflight, archived, lost, fenced, decision, replayEnd>>

TotalLoss ==
    /\ ~lost /\ lost' = TRUE
    /\ UNCHANGED <<flushed, confirmed, versions, inflight, archived, cursor, gaps, fenced, decision, replayEnd>>

\* The restore puts a version on the newest one it read, carrying its value,
\* before it lists. A PUT in flight then finds another version than it read.
Fence ==
    /\ CheckFence /\ lost /\ ~fenced /\ Len(versions) < MaxVersions + 1
    /\ fenced' = TRUE
    /\ versions' = Append(versions,
                          Version(IF Bounds = {} THEN 0 ELSE versions[Max(Bounds)].val, TRUE))
    /\ UNCHANGED <<flushed, confirmed, inflight, archived, cursor, gaps, lost, decision, replayEnd>>

Contiguous == {p \in 0..MaxPos : \A q \in 1..p : q \in archived}

Restore ==
    /\ lost /\ decision = "none" /\ (CheckFence => fenced)
    /\ LET newest   == IF Bounds = {} THEN 0 ELSE Max(Bounds)
           mark     == IF newest = 0 THEN 0 ELSE versions[newest].val
           end      == IF CheckPrefix THEN Max(Contiguous) ELSE Max(archived \cup {0})
           complete == /\ Bounds # {}
                       /\ CheckLocked => versions[newest].locked
                       /\ end >= mark
       IN /\ replayEnd' = end
          /\ decision' = IF complete THEN "complete" ELSE "required"
    /\ UNCHANGED <<flushed, confirmed, versions, inflight, archived, cursor, gaps, lost, fenced>>

Next == Commit \/ Confirm \/ StartPut \/ LandPut \/ Unlock \/ Delete \/ Archive \/ LoseSegment
        \/ TotalLoss \/ Fence \/ Restore

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
TypeOK ==
    /\ flushed \in 0..MaxPos /\ confirmed \in 0..flushed
    /\ cursor \in 0..flushed /\ archived \subseteq 1..cursor /\ gaps \in 0..1
    /\ lost \in BOOLEAN /\ fenced \in BOOLEAN /\ decision \in {"none", "complete", "required"}
    /\ replayEnd \in 0..MaxPos /\ Len(versions) <= MaxVersions + 1

\* H1, checked in every state after the decision too: a confirmation that
\* comes after the restore is held as well.
CompleteHoldsConfirmed == decision = "complete" => confirmed <= replayEnd
\* The same, judged by the archive and not by the replay's end.
CompleteContainsConfirmedHistory == decision = "complete" => (1..confirmed) \subseteq archived
\* The replay ends where the archive stops being contiguous, whatever the decision.
ContiguousReplay == decision # "none" => replayEnd \in Contiguous

\* Witnesses, which the safe model must violate.
CompleteAfterConfirmingUnreached == ~(decision = "complete" /\ confirmed > 0)
\* RecoveryRequired with a bound, a confirmed commit missing from the archive
\* and data archived past it.
RequiredAfterGapUnreached ==
    ~(/\ decision = "required" /\ Bounds # {} /\ confirmed > replayEnd
      /\ \E q \in archived : q > replayEnd + 1)
\* Complete after a confirmed commit, with a position missing and data
\* archived past it: a gap above the bound.
CompleteDespiteGapUnreached ==
    ~(/\ decision = "complete" /\ confirmed > 0
      /\ \E q \in archived : q > replayEnd + 1)
=============================================================================
