--------------------------- MODULE StatusEmission ---------------------------
(***************************************************************************)
(* How the cell emits statuses of one environment (#1094, phase 5 of       *)
(* #1062; plan section 4.3). StatusBinding.tla takes what this module      *)
(* proves as given: it emits each status in one atomic step.               *)
(*                                                                         *)
(* The cell holds the environment's EnvironmentRelease (the resource) and  *)
(* a durable record outside it that counts the statuses. Both can be       *)
(* deleted and created again. Two agents may emit at once: the elected one *)
(* and the one that lost its lease. An emitter observes the resource,      *)
(* reserves the next sequence in the record by an update conditional on    *)
(* the record and version it read, reads the resource again, and sends the *)
(* status only if what it observed still holds; otherwise the reservation  *)
(* is a gap.                                                               *)
(*                                                                         *)
(* What this gives StatusBinding: a sequence of a record is reserved once, *)
(* and statuses are ordered as their observations: within a record by      *)
(* sequence, and across records by the order the records were created. An *)
(* atomic emission (observe, reserve and send at one instant) has the same *)
(* two properties by construction, which is why StatusBinding can use it.  *)
(* A sent status is linearized at its reservation: the conditional update  *)
(* fixes the record live then, and the validation fixes the observation    *)
(* as unchanged from before the reservation to after it, by a version that *)
(* never comes back (resourceVersion in the code), so there is no ABA.     *)
(*                                                                         *)
(* This module is safety only. An emitter whose observation keeps changing *)
(* may abandon every reservation and never send; StatusBinding's H3        *)
(* assumes the elected agent's emission succeeds once the health stops     *)
(* changing.                                                               *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    MaxUID,            \* bound on creations of the resource
    MaxRec,            \* bound on creations of the record
    MaxSeq,            \* bound on reservations
    MaxFlips,          \* bound on changes of the resource's health
    Emitters,          \* the elected agent and the one that lost its lease
    CheckDurableSeq,   \* the sequence lives in the record, not in the resource
    CheckConditional,  \* a reservation lands only on the record and version read
    CheckValidate      \* a status is sent only if the observation still holds

VARIABLES
    crUID, nextUID,    \* the resource's UID (0 when absent), the next one
    recUID, nextRec,   \* the record's UID (0 when absent), the next one; UIDs count creations
    durableSeq,        \* the record's count
    crSeq,             \* what a counter kept in the resource would hold
    hv, flips,         \* the version of what an emitter observes, and its changes
    pc, obs, view, res, emitted,
    maxRes, dup,       \* ghost: highest sequence reserved per record; one reserved twice
    msgs               \* every status sent: [uid, rec, seq, hv]

vars == <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, hv, flips,
          pc, obs, view, res, emitted, maxRes, dup, msgs>>

NoRes == [rec |-> 0, seq |-> 0]

Init ==
    /\ crUID = 0 /\ nextUID = 1 /\ recUID = 0 /\ nextRec = 1
    /\ durableSeq = 0 /\ crSeq = 0 /\ hv = 0 /\ flips = 0
    /\ pc = [e \in Emitters |-> "idle"] /\ obs = [e \in Emitters |-> [uid |-> 0, hv |-> 0]]
    /\ view = [e \in Emitters |-> NoRes] /\ res = [e \in Emitters |-> NoRes]
    /\ emitted = 0 /\ maxRes = [k \in 1..MaxRec |-> 0] /\ dup = FALSE /\ msgs = {}

Create ==
    /\ crUID = 0 /\ nextUID <= MaxUID
    /\ crUID' = nextUID /\ nextUID' = nextUID + 1 /\ crSeq' = 0 /\ hv' = hv + 1
    /\ UNCHANGED <<recUID, nextRec, durableSeq, flips, pc, obs, view, res, emitted, maxRes, dup, msgs>>

ExternalDelete ==
    /\ crUID # 0 /\ crUID' = 0 /\ hv' = hv + 1
    /\ UNCHANGED <<nextUID, recUID, nextRec, durableSeq, crSeq, flips, pc, obs, view, res, emitted, maxRes, dup, msgs>>

\* The resource's health changes: what an emitter observes is a new version.
Flip ==
    /\ crUID # 0 /\ flips < MaxFlips /\ hv' = hv + 1 /\ flips' = flips + 1
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, pc, obs, view, res, emitted, maxRes, dup, msgs>>

CreateRecord ==
    /\ recUID = 0 /\ nextRec <= MaxRec
    /\ recUID' = nextRec /\ nextRec' = nextRec + 1 /\ durableSeq' = 0
    /\ UNCHANGED <<crUID, nextUID, crSeq, hv, flips, pc, obs, view, res, emitted, maxRes, dup, msgs>>

DeleteRecord ==
    /\ recUID # 0 /\ recUID' = 0
    /\ UNCHANGED <<crUID, nextUID, nextRec, durableSeq, crSeq, hv, flips, pc, obs, view, res, emitted, maxRes, dup, msgs>>

ReadRecord(e) ==
    /\ recUID # 0
    /\ view' = [view EXCEPT ![e] = [rec |-> recUID, seq |-> durableSeq]]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, hv, flips, pc, obs, res, emitted, maxRes, dup, msgs>>

Observe(e) ==
    /\ pc[e] = "idle" /\ crUID # 0
    /\ obs' = [obs EXCEPT ![e] = [uid |-> crUID, hv |-> hv]]
    /\ pc' = [pc EXCEPT ![e] = "observed"]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, hv, flips, view, res, emitted, maxRes, dup, msgs>>

Reserve(e) ==
    /\ pc[e] = "observed" /\ view[e].rec # 0 /\ recUID # 0 /\ emitted < MaxSeq
    /\ CheckConditional => view[e] = [rec |-> recUID, seq |-> durableSeq]
    /\ LET s == IF CheckDurableSeq THEN view[e].seq + 1 ELSE crSeq + 1
       IN /\ durableSeq' = IF CheckDurableSeq THEN s ELSE durableSeq
          /\ crSeq' = IF CheckDurableSeq THEN crSeq ELSE s
          /\ view' = [view EXCEPT ![e] = [rec |-> view[e].rec, seq |-> IF CheckDurableSeq THEN s ELSE view[e].seq]]
          /\ res' = [res EXCEPT ![e] = [rec |-> view[e].rec, seq |-> s]]
          /\ dup' = (dup \/ s <= maxRes[view[e].rec])
          /\ maxRes' = [maxRes EXCEPT ![view[e].rec] = IF s > @ THEN s ELSE @]
    /\ emitted' = emitted + 1
    /\ pc' = [pc EXCEPT ![e] = "reserved"]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, hv, flips, obs, msgs>>

Holds(e) == crUID = obs[e].uid /\ hv = obs[e].hv

Send(e) ==
    /\ pc[e] = "reserved"
    /\ CheckValidate => Holds(e)
    /\ msgs' = msgs \cup {[uid |-> obs[e].uid, rec |-> res[e].rec, seq |-> res[e].seq, hv |-> obs[e].hv]}
    /\ pc' = [pc EXCEPT ![e] = "idle"]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, hv, flips, obs, view, res, emitted, maxRes, dup>>

\* It drops the status (the observation changed) or stops: the reservation is a gap.
Abort(e) ==
    /\ pc[e] # "idle" /\ pc' = [pc EXCEPT ![e] = "idle"]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, hv, flips, obs, view, res, emitted, maxRes, dup, msgs>>

Next ==
    \/ Create \/ ExternalDelete \/ Flip \/ CreateRecord \/ DeleteRecord
    \/ \E e \in Emitters : ReadRecord(e) \/ Observe(e) \/ Reserve(e) \/ Send(e) \/ Abort(e)

Spec == Init /\ [][Next]_vars

EmitterSymmetry == Permutations(Emitters)

-----------------------------------------------------------------------------
(* Properties. *)

\* One sequence of one record is reserved once: every reservation in a record is
\* above every earlier one in it.
ReservationUnique == ~dup

\* Statuses of one resource are ordered as their observations: within a record by
\* sequence, and a status of a newer record never carries an older observation
\* than one of an older record.
ObservationOrder ==
    \A m1, m2 \in msgs :
        (m1.uid = m2.uid /\ (m1.rec < m2.rec \/ (m1.rec = m2.rec /\ m1.seq < m2.seq)))
            => m1.hv <= m2.hv

TypeOK ==
    /\ crUID \in 0..MaxUID /\ recUID \in 0..MaxRec
    /\ durableSeq \in 0..MaxSeq /\ crSeq \in 0..MaxSeq /\ emitted \in 0..MaxSeq
    /\ pc \in [Emitters -> {"idle", "observed", "reserved"}]
    /\ \A m \in msgs : m.uid \in 1..MaxUID /\ m.rec \in 1..MaxRec /\ m.seq \in 1..MaxSeq
=============================================================================
