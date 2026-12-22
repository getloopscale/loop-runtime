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
(* Every status ever emitted stays deliverable, in any order, more than    *)
(* once. The agent may report a stale read of any UID the cell ever had.   *)
(* DeliveryProtocol.tla orders statuses by incarnation and sequence; this  *)
(* model checks that the durable sequence and the binding give that order  *)
(* when an incarnation is recreated within the same epoch.                 *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxUID,           \* bound on creations of the resource
    MaxSeq,           \* bound on statuses emitted
    CheckDurableSeq,  \* the sequence lives outside the resource and never restarts
    CheckBoundUID,    \* the API accepts a status only from the bound UID
    CheckRetired,     \* a replaced UID is never bound again
    CheckInvalidate   \* a rebinding forgets what was accepted from the old UID

VARIABLES
    crUID,      \* cell: UID of the resource, 0 when absent
    nextUID,    \* cell: UID the next creation gets
    durableSeq, \* cell: last sequence reserved in the durable record
    crSeq,      \* cell: last sequence of the current resource (what a per-resource counter would be)
    emitted,    \* cell: statuses emitted so far
    msgs,       \* every status ever emitted: [uid, seq, ready]
    bound,      \* API: bound UID, 0 before the first acknowledgement
    retired,    \* API: UIDs that were bound and replaced
    accSeq,     \* API: highest sequence accepted
    accUID,     \* API: UID of the last accepted status, 0 after a rebinding
    accReady    \* API: readiness of the last accepted status

vars == <<crUID, nextUID, durableSeq, crSeq, emitted, msgs, bound, retired, accSeq, accUID, accReady>>

Created == 1..(nextUID - 1)
NextSeq == IF CheckDurableSeq THEN durableSeq + 1 ELSE crSeq + 1

Init ==
    /\ crUID = 0 /\ nextUID = 1 /\ durableSeq = 0 /\ crSeq = 0 /\ emitted = 0
    /\ msgs = {}
    /\ bound = 0 /\ retired = {} /\ accSeq = 0 /\ accUID = 0 /\ accReady = FALSE

\* The agent creates the resource; a creation always gets a new UID.
Create ==
    /\ crUID = 0 /\ nextUID <= MaxUID
    /\ crUID' = nextUID /\ nextUID' = nextUID + 1 /\ crSeq' = 0
    /\ UNCHANGED <<durableSeq, emitted, msgs, bound, retired, accSeq, accUID, accReady>>

\* Someone deletes the resource from outside the platform.
ExternalDelete ==
    /\ crUID # 0
    /\ crUID' = 0
    /\ UNCHANGED <<nextUID, durableSeq, crSeq, emitted, msgs, bound, retired, accSeq, accUID, accReady>>

\* The operator reserves the next sequence, then emits a status of the resource.
Emit(r) ==
    /\ crUID # 0 /\ emitted < MaxSeq
    /\ LET s == NextSeq
       IN /\ msgs' = msgs \cup {[uid |-> crUID, seq |-> s, ready |-> r]}
          /\ durableSeq' = IF CheckDurableSeq THEN s ELSE durableSeq
          /\ crSeq' = s
    /\ emitted' = emitted + 1
    /\ UNCHANGED <<crUID, nextUID, bound, retired, accSeq, accUID, accReady>>

\* First acknowledgement: the agent read back the resource (u may be a stale read
\* of any UID the cell had) and the API binds it.
Bind(u) ==
    /\ bound = 0 /\ u \in Created
    /\ CheckRetired => u \notin retired
    /\ bound' = u
    /\ UNCHANGED <<crUID, nextUID, durableSeq, crSeq, emitted, msgs, retired, accSeq, accUID, accReady>>

\* The agent shows the bound UID is gone (a consistent read finds another
\* resource) and reports u, possibly a stale read. The API binds u.
Rebind(u) ==
    /\ bound # 0 /\ crUID # bound /\ u \in Created /\ u # bound
    /\ CheckRetired => u \notin retired
    /\ bound' = u
    /\ retired' = retired \cup {bound}
    /\ IF CheckInvalidate
       THEN /\ accUID' = 0 /\ accReady' = FALSE
       ELSE UNCHANGED <<accUID, accReady>>
    /\ UNCHANGED <<crUID, nextUID, durableSeq, crSeq, emitted, msgs, accSeq>>

\* A status reaches the API.
Receive ==
    \E m \in msgs :
       /\ m.seq > accSeq
       /\ CheckBoundUID => m.uid = bound
       /\ accSeq' = m.seq /\ accUID' = m.uid /\ accReady' = m.ready
       /\ UNCHANGED <<crUID, nextUID, durableSeq, crSeq, emitted, msgs, bound, retired>>

Next ==
    \/ Create \/ ExternalDelete \/ Receive
    \/ \E r \in BOOLEAN : Emit(r)
    \/ \E u \in 1..MaxUID : Bind(u) \/ Rebind(u)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Properties. *)

\* What the API accepted last came from the UID it has bound.
AcceptedFromBound == accUID # 0 => accUID = bound

\* Nothing the API accepted came from a UID it replaced.
NoRetiredAccepted == accUID # 0 => accUID \notin retired

\* The accepted sequence never goes back.
AcceptMonotonic == [][accSeq' >= accSeq]_vars

\* While the bound UID is the live resource, its next status can be accepted:
\* its sequence is above every sequence the API accepted. A recreated resource
\* that started its count again would never be heard.
BoundIncarnationAudible ==
    (crUID # 0 /\ crUID = bound) => NextSeq > accSeq

TypeOK ==
    /\ crUID \in 0..MaxUID /\ nextUID \in 1..(MaxUID + 1)
    /\ bound \in 0..MaxUID /\ retired \subseteq 1..MaxUID
    /\ accUID \in 0..MaxUID /\ accReady \in BOOLEAN
    /\ accSeq \in Nat /\ durableSeq \in Nat /\ crSeq \in Nat
=============================================================================
