---------------------------- MODULE StatusBinding ----------------------------
(***************************************************************************)
(* Status sequence and resource UID binding of one environment in one cell *)
(* (#1094, phase 5 of #1062; plan section 4.3).                            *)
(*                                                                         *)
(* The EnvironmentRelease of the environment can be deleted and created    *)
(* again with the same name and generation; each creation gets a new UID.  *)
(* The operator reserves the next status sequence in a durable record of   *)
(* the cell, outside the resource, before it emits a status. The API binds *)
(* the UID the agent read back on the first acknowledgement, accepts a     *)
(* status only from the bound UID and only with a sequence above the last  *)
(* one it accepted, and binds a new UID only when the agent shows the      *)
(* bound one is gone. A rebinding forgets what the API accepted from the   *)
(* previous UID, and a UID once replaced is never bound again.             *)
(*                                                                         *)
(* Two more failures (c4 of #1094):                                        *)
(*                                                                         *)
(* - Two emitters. The operator that lost its lease may still be finishing *)
(*   a round while its successor works, each with its own last read of the *)
(*   record. A reservation is a conditional update of the record: it lands *)
(*   only on the version the emitter read.                                 *)
(* - The record itself is deleted. A new record starts its count again, so *)
(*   the record has an identity (its UID) that every status carries. The   *)
(*   API binds the pair (resource UID, record UID); a new record is bound  *)
(*   like a new resource, after the agent shows the bound record is gone,  *)
(*   and its sequence starts a new count that nothing of the old record    *)
(*   can enter.                                                            *)
(*                                                                         *)
(* Every status ever emitted stays deliverable, in any order, more than    *)
(* once. The agent may report a stale read of any UID the cell ever had.   *)
(* DeliveryProtocol.tla orders statuses by incarnation and sequence; this  *)
(* model checks that the durable sequence and the binding give that order  *)
(* when an incarnation, or the record, is recreated within the same epoch. *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxUID,             \* bound on creations of the resource
    MaxRec,             \* bound on creations of the durable record
    MaxSeq,             \* bound on statuses emitted
    Emitters,           \* operators that may emit: the leader and the one that lost the lease
    CheckDurableSeq,    \* the sequence lives outside the resource and never restarts
    CheckBoundUID,      \* the API accepts a status only from the bound UID
    CheckRetired,       \* a replaced UID or record is never bound again
    CheckInvalidate,    \* a rebinding forgets what was accepted from the old UID
    CheckConditional,   \* a reservation lands only on the record version the emitter read
    CheckRecordBinding  \* the API binds the record too, and a new record starts a new count

VARIABLES
    crUID,      \* cell: UID of the resource, 0 when absent
    nextUID,    \* cell: UID the next creation gets
    recUID,     \* cell: UID of the durable record, 0 when absent
    nextRec,    \* cell: UID the next record gets
    durableSeq, \* cell: last sequence reserved in the durable record
    crSeq,      \* cell: last sequence of the current resource (what a per-resource counter would be)
    view,       \* cell: each emitter's last read of the record, [rec, seq]
    emitted,    \* cell: statuses emitted so far
    msgs,       \* every status ever emitted: [uid, rec, seq, ready]
    bound,      \* API: bound UID, 0 before the first acknowledgement
    boundRec,   \* API: bound record
    retired,    \* API: UIDs that were bound and replaced
    retiredRec, \* API: records that were bound and replaced
    accSeq,     \* API: highest sequence accepted under the bound record
    accUID,     \* API: UID of the last accepted status, 0 after a rebinding
    accRec,     \* API: record of the last accepted status, 0 after a rebinding
    accReady    \* API: readiness of the last accepted status

vars == <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, view, emitted, msgs,
          bound, boundRec, retired, retiredRec, accSeq, accUID, accRec, accReady>>
cellVars == <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, view, emitted, msgs>>
apiVars == <<bound, boundRec, retired, retiredRec, accSeq, accUID, accRec, accReady>>

Created == 1..(nextUID - 1)
CreatedRec == 1..(nextRec - 1)
NoView == [rec |-> 0, seq |-> 0]

\* The sequence the emitter would reserve next from what it read.
NextSeqOf(e) == IF CheckDurableSeq THEN view[e].seq + 1 ELSE crSeq + 1

Init ==
    /\ crUID = 0 /\ nextUID = 1 /\ recUID = 0 /\ nextRec = 1
    /\ durableSeq = 0 /\ crSeq = 0 /\ emitted = 0
    /\ view = [e \in Emitters |-> NoView]
    /\ msgs = {}
    /\ bound = 0 /\ boundRec = 0 /\ retired = {} /\ retiredRec = {}
    /\ accSeq = 0 /\ accUID = 0 /\ accRec = 0 /\ accReady = FALSE

\* The agent creates the resource; a creation always gets a new UID.
Create ==
    /\ crUID = 0 /\ nextUID <= MaxUID
    /\ crUID' = nextUID /\ nextUID' = nextUID + 1 /\ crSeq' = 0
    /\ UNCHANGED <<recUID, nextRec, durableSeq, view, emitted, msgs>>
    /\ UNCHANGED apiVars

\* Someone deletes the resource from outside the platform.
ExternalDelete ==
    /\ crUID # 0
    /\ crUID' = 0
    /\ UNCHANGED <<nextUID, recUID, nextRec, durableSeq, crSeq, view, emitted, msgs>>
    /\ UNCHANGED apiVars

\* The operator creates the durable record when there is none; it starts at 0.
CreateRecord ==
    /\ recUID = 0 /\ nextRec <= MaxRec
    /\ recUID' = nextRec /\ nextRec' = nextRec + 1 /\ durableSeq' = 0
    /\ UNCHANGED <<crUID, nextUID, crSeq, view, emitted, msgs>>
    /\ UNCHANGED apiVars

\* Someone deletes the durable record from outside the platform.
DeleteRecord ==
    /\ recUID # 0
    /\ recUID' = 0
    /\ UNCHANGED <<crUID, nextUID, nextRec, durableSeq, crSeq, view, emitted, msgs>>
    /\ UNCHANGED apiVars

\* An emitter reads the record.
ReadRecord(e) ==
    /\ recUID # 0
    /\ view' = [view EXCEPT ![e] = [rec |-> recUID, seq |-> durableSeq]]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, emitted, msgs>>
    /\ UNCHANGED apiVars

\* An emitter reserves the next sequence from what it read, then emits a status of
\* the resource under the record it read. Conditional: the reservation lands only if
\* the record is the one read, at the version read. Without it, the write lands on
\* whatever record is there.
Emit(e, r) ==
    /\ crUID # 0 /\ emitted < MaxSeq /\ view[e].rec # 0 /\ recUID # 0
    /\ CheckConditional => (view[e].rec = recUID /\ view[e].seq = durableSeq)
    /\ LET s == NextSeqOf(e)
       IN /\ msgs' = msgs \cup {[uid |-> crUID, rec |-> view[e].rec, seq |-> s, ready |-> r]}
          /\ durableSeq' = IF CheckDurableSeq THEN s ELSE durableSeq
          /\ view' = [view EXCEPT ![e] = [rec |-> view[e].rec, seq |-> IF CheckDurableSeq THEN s ELSE view[e].seq]]
          /\ crSeq' = s
    /\ emitted' = emitted + 1
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec>>
    /\ UNCHANGED apiVars

\* First acknowledgement: the agent read back the resource and the record (u and k
\* may be stale reads of any the cell had) and the API binds them.
Bind(u, k) ==
    /\ bound = 0 /\ u \in Created /\ k \in CreatedRec
    /\ CheckRetired => (u \notin retired /\ k \notin retiredRec)
    /\ bound' = u /\ boundRec' = IF CheckRecordBinding THEN k ELSE 0
    /\ UNCHANGED <<retired, retiredRec, accSeq, accUID, accRec, accReady>>
    /\ UNCHANGED cellVars

\* The agent shows the bound UID, or the bound record, is gone (a consistent read
\* finds another one or none) and reports u and k, possibly stale reads. The API binds
\* them. A new record starts a new count: what was accepted under the old one is
\* forgotten with it. Without record binding the API knows no record, and a rebinding
\* is shown by the resource alone.
Rebind(u, k) ==
    /\ bound # 0 /\ u \in Created /\ k \in CreatedRec
    /\ LET uidGone == crUID # bound
           recGone == CheckRecordBinding /\ recUID # boundRec
           newRec  == CheckRecordBinding /\ k # boundRec
       IN /\ uidGone \/ recGone
          /\ u # bound \/ newRec
          /\ uidGone \/ u = bound
          /\ newRec => recGone
          /\ CheckRetired => (u = bound \/ u \notin retired)
          /\ CheckRetired => (~newRec \/ k \notin retiredRec)
          /\ bound' = u
          /\ retired' = IF u # bound THEN retired \cup {bound} ELSE retired
          /\ boundRec' = IF CheckRecordBinding THEN k ELSE boundRec
          /\ retiredRec' = IF newRec THEN retiredRec \cup {boundRec} ELSE retiredRec
          /\ accSeq' = IF newRec THEN 0 ELSE accSeq
    /\ IF CheckInvalidate
       THEN /\ accUID' = 0 /\ accRec' = 0 /\ accReady' = FALSE
       ELSE UNCHANGED <<accUID, accRec, accReady>>
    /\ UNCHANGED cellVars

\* A status reaches the API.
Receive ==
    \E m \in msgs :
       /\ m.seq > accSeq
       /\ CheckBoundUID => m.uid = bound
       /\ CheckRecordBinding => m.rec = boundRec
       /\ accSeq' = m.seq /\ accUID' = m.uid /\ accRec' = m.rec /\ accReady' = m.ready
       /\ UNCHANGED <<bound, boundRec, retired, retiredRec>>
       /\ UNCHANGED cellVars

Next ==
    \/ Create \/ ExternalDelete \/ CreateRecord \/ DeleteRecord \/ Receive
    \/ \E e \in Emitters : ReadRecord(e) \/ \E r \in BOOLEAN : Emit(e, r)
    \/ \E u \in 1..MaxUID, k \in 1..MaxRec : Bind(u, k) \/ Rebind(u, k)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Properties. *)

\* What the API accepted last came from the UID it has bound.
AcceptedFromBound == accUID # 0 => accUID = bound

\* Nothing the API accepted came from a UID or a record it replaced.
NoRetiredAccepted == accUID # 0 => (accUID \notin retired /\ accRec \notin retiredRec)

\* Under one record binding, the accepted sequence never goes back.
AcceptMonotonic == [][boundRec' = boundRec => accSeq' >= accSeq]_vars

\* One sequence of one resource under one record names one status: two emitters
\* never reserve the same sequence for different observations, so the API cannot
\* take an older observation in place of a newer one with the same number.
OneStatusPerSequence ==
    \A m1, m2 \in msgs :
        (m1.uid = m2.uid /\ m1.rec = m2.rec /\ m1.seq = m2.seq) => m1 = m2

\* While the bound UID is the live resource and the record is the bound one (or the
\* API binds no record), the count its next status is reserved from is at or above
\* every sequence the API accepted, so that status can be heard. A resource or a
\* record that started its count again would never be heard.
Counter == IF CheckDurableSeq THEN durableSeq ELSE crSeq
BoundIncarnationAudible ==
    (/\ crUID # 0 /\ crUID = bound /\ recUID # 0
     /\ (CheckRecordBinding => recUID = boundRec))
       => Counter >= accSeq

TypeOK ==
    /\ crUID \in 0..MaxUID /\ nextUID \in 1..(MaxUID + 1)
    /\ recUID \in 0..MaxRec /\ nextRec \in 1..(MaxRec + 1)
    /\ bound \in 0..MaxUID /\ retired \subseteq 1..MaxUID
    /\ boundRec \in 0..MaxRec /\ retiredRec \subseteq 1..MaxRec
    /\ accUID \in 0..MaxUID /\ accRec \in 0..MaxRec /\ accReady \in BOOLEAN
    /\ accSeq \in Nat /\ durableSeq \in Nat /\ crSeq \in Nat
=============================================================================
