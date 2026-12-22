---------------------------- MODULE StatusBinding ----------------------------
(***************************************************************************)
(* Status sequence and binding of one environment in one cell (#1094,      *)
(* phase 5 of #1062; plan section 4.3).                                    *)
(*                                                                         *)
(* The cell holds the environment's EnvironmentRelease (the resource) and  *)
(* a durable record outside it that counts the statuses. Both can be       *)
(* deleted and created again, and each creation gets a new UID. Two agents *)
(* may emit at once: the elected one and the one that lost its lease and   *)
(* is still finishing a round.                                             *)
(*                                                                         *)
(* An emitter observes the resource, reserves the next sequence in the     *)
(* record by a conditional update (it lands only on the record it read, at *)
(* the version it read), checks that what it observed has not changed, and *)
(* sends the status: resource UID, record UID, sequence, observation.      *)
(*                                                                         *)
(* The API binds a pair (resource UID, record UID) and a binding           *)
(* generation it raises on every new binding. It accepts a status only of  *)
(* the bound pair and with a sequence above the last one accepted. Statuses *)
(* are ordered by (generation, sequence). A new resource UID is bound by   *)
(* an acknowledgement that shows the bound one gone (AckAttempt). A new    *)
(* record is bound by a status that names the bound record as replaced:    *)
(* the agent learns which record is bound (from the API's refusal) before  *)
(* it reserves, and its reservation lands, by the conditional update, in   *)
(* another record, which proves the bound one gone and the new one newer.  *)
(* The API binds the new record only if the named one is still the bound   *)
(* one, and accepts that status in the same step. No command is needed, so *)
(* a cell that lost its records is heard again on its next status. A new   *)
(* binding retires what it replaces for good; a new record starts its      *)
(* count again under the new generation.                                   *)
(*                                                                         *)
(* Every status ever sent stays deliverable, in any order, more than once. *)
(* A report may name a stale UID of anything the cell ever had. That the   *)
(* bound resource or record is gone is a fact once true: UIDs are never    *)
(* reused.                                                                 *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    MaxUID,              \* bound on creations of the resource
    MaxRec,              \* bound on creations of the record
    MaxSeq,              \* bound on reservations
    MaxFlips,            \* bound on changes of the resource's health
    Emitters,            \* the elected agent and the one that lost its lease
    CheckDurableSeq,     \* the sequence lives in the record, not in the resource
    CheckConditional,    \* a reservation lands only on the record and version read
    CheckValidate,       \* a status is sent only if the observation still holds
    CheckBoundUID,       \* a status is accepted only from the bound resource UID
    CheckRecordBinding,  \* the API binds the record too, and a new record starts a new count
    CheckRecordMatch,    \* a status is accepted only from the bound record
    CheckRecordRecovery, \* a status may bind a new record, with no command
    CheckReplaces,       \* the API binds a new record only if the status names the bound one
    CheckLearnFirst,     \* the agent learns the bound record before it reserves
    CheckGone,           \* a new resource UID is bound only if the bound one is gone
    CheckRetired,        \* a replaced UID or record is never bound again
    CheckInvalidate      \* a new binding forgets what was accepted

VARIABLES
    crUID, nextUID,      \* cell: the resource's UID (0 when absent), the next one
    recUID, nextRec,     \* cell: the record's UID (0 when absent), the next one
    durableSeq,          \* cell: the record's count
    crSeq,               \* cell: what a counter kept in the resource would hold
    health, hv, flips,   \* cell: the resource's health and its version
    pc, obs, view, res,  \* emitters: step, observation, last read of the record, reservation
    learned,             \* emitters: the bound record as the API last told them
    emitted, cnt,        \* reservations made, and how many per (record, sequence)
    msgs,                \* every status ever sent
    bound, boundRec,     \* API: the bound pair (0 before the first acknowledgement)
    retired, retiredRec, \* API: what was bound and replaced
    gen,                 \* API: the binding generation
    accSeq, accUID, accRec, accReady, \* API: the last accepted status (UIDs 0 after a new binding)
    hiHv, regressed      \* ghost: newest observation accepted per resource; an older one accepted

cellVars == <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, hv, flips,
              pc, obs, view, res, learned, emitted, cnt, msgs>>
apiVars == <<bound, boundRec, retired, retiredRec, gen, accSeq, accUID, accRec, accReady, hiHv, regressed>>
vars == <<cellVars, apiVars>>

Created == 1..(nextUID - 1)
CreatedRec == 1..(nextRec - 1)
Gone(u) == u \in Created /\ u # crUID
Counter == IF CheckDurableSeq THEN durableSeq ELSE crSeq
NoRes == [rec |-> 0, seq |-> 0]
NoObs == [uid |-> 0, hv |-> 0, ready |-> FALSE]

Init ==
    /\ crUID = 0 /\ nextUID = 1 /\ recUID = 0 /\ nextRec = 1
    /\ durableSeq = 0 /\ crSeq = 0 /\ health = FALSE /\ hv = 0 /\ flips = 0
    /\ pc = [e \in Emitters |-> "idle"] /\ obs = [e \in Emitters |-> NoObs]
    /\ view = [e \in Emitters |-> NoRes] /\ res = [e \in Emitters |-> NoRes]
    /\ learned = [e \in Emitters |-> 0]
    /\ emitted = 0 /\ cnt = [k \in 1..MaxRec |-> [s \in 1..MaxSeq |-> 0]]
    /\ msgs = {}
    /\ bound = 0 /\ boundRec = 0 /\ retired = {} /\ retiredRec = {} /\ gen = 0
    /\ accSeq = 0 /\ accUID = 0 /\ accRec = 0 /\ accReady = FALSE
    /\ hiHv = [u \in 1..MaxUID |-> 0] /\ regressed = FALSE

-----------------------------------------------------------------------------
(* The cell. *)

\* The agent creates the resource (a command); a creation gets a new UID and a
\* health not yet observed.
Create ==
    /\ crUID = 0 /\ nextUID <= MaxUID
    /\ crUID' = nextUID /\ nextUID' = nextUID + 1 /\ crSeq' = 0
    /\ health' = FALSE /\ hv' = hv + 1
    /\ UNCHANGED <<recUID, nextRec, durableSeq, flips, pc, obs, view, res, learned, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

ExternalDelete ==
    /\ crUID # 0 /\ crUID' = 0 /\ hv' = hv + 1
    /\ UNCHANGED <<nextUID, recUID, nextRec, durableSeq, crSeq, health, flips,
                   pc, obs, view, res, learned, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

\* The resource's health changes.
Flip ==
    /\ crUID # 0 /\ flips < MaxFlips
    /\ health' = ~health /\ hv' = hv + 1 /\ flips' = flips + 1
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, pc, obs, view, res, learned, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

\* An emitter creates the record when there is none; it starts at 0.
CreateRecord ==
    /\ recUID = 0 /\ nextRec <= MaxRec
    /\ recUID' = nextRec /\ nextRec' = nextRec + 1 /\ durableSeq' = 0
    /\ UNCHANGED <<crUID, nextUID, crSeq, health, hv, flips, pc, obs, view, res, learned, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

DeleteRecord ==
    /\ recUID # 0 /\ recUID' = 0
    /\ UNCHANGED <<crUID, nextUID, nextRec, durableSeq, crSeq, health, hv, flips,
                   pc, obs, view, res, learned, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

\* An emitter reads the record, at any moment.
ReadRecord(e) ==
    /\ recUID # 0
    /\ view' = [view EXCEPT ![e] = [rec |-> recUID, seq |-> durableSeq]]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, hv, flips,
                   pc, obs, res, learned, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

\* An emitter observes the resource.
Observe(e) ==
    /\ pc[e] = "idle" /\ crUID # 0
    /\ obs' = [obs EXCEPT ![e] = [uid |-> crUID, hv |-> hv, ready |-> health]]
    /\ pc' = [pc EXCEPT ![e] = "observed"]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, hv, flips,
                   view, res, learned, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

\* It reserves the next sequence from what it read of the record.
Reserve(e) ==
    /\ pc[e] = "observed" /\ view[e].rec # 0 /\ recUID # 0 /\ emitted < MaxSeq
    /\ CheckConditional => view[e] = [rec |-> recUID, seq |-> durableSeq]
    /\ LET s == IF CheckDurableSeq THEN view[e].seq + 1 ELSE crSeq + 1
       IN /\ durableSeq' = IF CheckDurableSeq THEN s ELSE durableSeq
          /\ crSeq' = s
          /\ view' = [view EXCEPT ![e] = [rec |-> view[e].rec, seq |-> IF CheckDurableSeq THEN s ELSE view[e].seq]]
          /\ res' = [res EXCEPT ![e] = [rec |-> view[e].rec, seq |-> s]]
          /\ cnt' = [cnt EXCEPT ![view[e].rec][s] = @ + 1]
    /\ emitted' = emitted + 1
    /\ pc' = [pc EXCEPT ![e] = "reserved"]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, health, hv, flips, obs, learned, msgs>>
    /\ UNCHANGED apiVars

\* It reads the resource again and sends the status if nothing changed since it
\* observed it.
Send(e) ==
    /\ pc[e] = "reserved"
    /\ CheckValidate => (crUID = obs[e].uid /\ hv = obs[e].hv)
    /\ msgs' = msgs \cup {[uid |-> obs[e].uid, rec |-> res[e].rec, seq |-> res[e].seq,
                           ready |-> obs[e].ready, hv |-> obs[e].hv,
                           replaces |-> IF learned[e] # res[e].rec THEN learned[e] ELSE 0]}
    /\ pc' = [pc EXCEPT ![e] = "idle"]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, hv, flips,
                   obs, view, res, learned, emitted, cnt>>
    /\ UNCHANGED apiVars

\* It learns which record the API has bound: the API's refusal of a status names
\* it. With CheckLearnFirst, only before it reserves in this round.
Learn(e) ==
    /\ IF CheckLearnFirst THEN pc[e] = "observed" ELSE pc[e] \in {"observed", "reserved"}
    /\ learned' = [learned EXCEPT ![e] = boundRec]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, hv, flips,
                   pc, obs, view, res, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

\* It crashes, loses its lease, or finds the observation changed: what it reserved is a gap.
Abort(e) ==
    /\ pc[e] # "idle" /\ pc' = [pc EXCEPT ![e] = "idle"]
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, hv, flips,
                   obs, view, res, learned, emitted, cnt, msgs>>
    /\ UNCHANGED apiVars

-----------------------------------------------------------------------------
(* The API. *)

Forget ==
    IF CheckInvalidate
    THEN accUID' = 0 /\ accRec' = 0 /\ accReady' = FALSE
    ELSE UNCHANGED <<accUID, accRec, accReady>>

\* First acknowledgement: the agent read back the resource and the record (u and
\* k may be stale reads) and the API binds them.
Bind(u, k) ==
    /\ bound = 0 /\ u \in Created /\ k \in CreatedRec
    /\ CheckRetired => (u \notin retired /\ k \notin retiredRec)
    /\ bound' = u /\ boundRec' = (IF CheckRecordBinding THEN k ELSE 0) /\ gen' = gen + 1
    /\ UNCHANGED <<retired, retiredRec, accSeq, accUID, accRec, accReady, hiHv, regressed>>
    /\ UNCHANGED cellVars

\* An acknowledgement shows the bound resource gone and names u (maybe stale).
RebindResource(u) ==
    /\ bound # 0 /\ u \in Created /\ u # bound
    /\ CheckGone => Gone(bound)
    /\ CheckRetired => u \notin retired
    /\ bound' = u /\ retired' = retired \cup {bound} /\ gen' = gen + 1
    /\ Forget
    /\ UNCHANGED <<boundRec, retiredRec, accSeq, hiHv, regressed>>
    /\ UNCHANGED cellVars

Accept(m) ==
    /\ accSeq' = m.seq /\ accUID' = m.uid /\ accRec' = m.rec /\ accReady' = m.ready
    /\ regressed' = (regressed \/ m.hv < hiHv[m.uid])
    /\ hiHv' = [hiHv EXCEPT ![m.uid] = IF m.hv > @ THEN m.hv ELSE @]

\* A status of the bound pair reaches the API.
Receive(m) ==
    /\ m.seq > accSeq
    /\ CheckBoundUID => m.uid = bound
    /\ (CheckRecordBinding /\ CheckRecordMatch) => m.rec = boundRec
    /\ Accept(m)
    /\ UNCHANGED <<bound, boundRec, retired, retiredRec, gen>>
    /\ UNCHANGED cellVars

\* A status of another record reaches the API, naming the record it replaces. If
\* that is the bound one, the API binds the status's record, retires the old one,
\* raises the generation and accepts the status, in one transaction. The status
\* may be late: its record may be gone too by now.
RebindRecord(m) ==
    /\ CheckRecordBinding /\ CheckRecordRecovery
    /\ bound # 0 /\ boundRec # 0 /\ m.rec # boundRec
    /\ CheckReplaces => m.replaces = boundRec
    /\ CheckBoundUID => m.uid = bound
    /\ CheckRetired => m.rec \notin retiredRec
    /\ boundRec' = m.rec /\ retiredRec' = retiredRec \cup {boundRec} /\ gen' = gen + 1
    /\ Accept(m)
    /\ UNCHANGED <<bound, retired>>
    /\ UNCHANGED cellVars

ApiStep(m) == Receive(m) \/ RebindRecord(m)

Next ==
    \/ Create \/ ExternalDelete \/ Flip \/ CreateRecord \/ DeleteRecord
    \/ \E e \in Emitters : ReadRecord(e) \/ Observe(e) \/ Reserve(e) \/ Send(e) \/ Learn(e) \/ Abort(e)
    \/ \E u \in 1..MaxUID, k \in 1..MaxRec : Bind(u, k)
    \/ \E u \in 1..MaxUID : RebindResource(u)
    \/ \E m \in msgs : ApiStep(m)

\* The API keeps serving: a status it can take is taken. The cell needs no fairness.
Spec == Init /\ [][Next]_vars /\ WF_vars(\E m \in msgs : ApiStep(m))

\* The two emitters run the same code: a state and its mirror are checked once.
EmitterSymmetry == Permutations(Emitters)

-----------------------------------------------------------------------------
(* Properties. *)

\* What the API accepted last came from the pair it has bound.
AcceptedFromBoundPair ==
    accUID # 0 => (accUID = bound /\ (CheckRecordBinding => accRec = boundRec))

\* Nothing replaced is bound again, and nothing accepted came from it.
NoRetiredRebound == bound \notin retired /\ boundRec \notin retiredRec
NoRetiredAccepted == accUID # 0 => (accUID \notin retired /\ accRec \notin retiredRec)

\* What lives in the cell is never retired.
LiveNeverRetired == crUID \notin retired /\ recUID \notin retiredRec

\* Every status the live pair sends that the API can act on (a status of the bound
\* record, or one that names the bound record as replaced) is heard: the API
\* accepts it or a newer status of that pair, unless the pair changes first. This
\* covers the recovery of a lost record, through Next and with no command, and
\* every status after it.
Actionable(u, k, s) ==
    /\ crUID = u /\ recUID = k /\ bound = u
    /\ \E m \in msgs : m.uid = u /\ m.rec = k /\ m.seq = s /\ (m.rec = boundRec \/ m.replaces = boundRec)
Heard(u, k, s) == accUID = u /\ accRec = k /\ accSeq >= s
RecordAudible ==
    \A u \in 1..MaxUID, k \in 1..MaxRec, s \in 1..MaxSeq :
        Actionable(u, k, s) ~> (Heard(u, k, s) \/ crUID # u \/ recUID # k \/ bound # u)

\* One sequence of one record is reserved once.
ReservationUnique == \A k \in 1..MaxRec, s \in 1..MaxSeq : cnt[k][s] <= 1

\* While the bound pair is live, the count the next status is reserved from is at
\* or above what the API accepted, so that status can be heard.
BoundIncarnationAudible ==
    (/\ crUID # 0 /\ crUID = bound /\ recUID # 0
     /\ (CheckRecordBinding => recUID = boundRec))
       => Counter >= accSeq

\* The API never accepts an observation of a resource older than one it accepted.
NoRegressAccepted == ~regressed

\* Accepted statuses are ordered by (generation, sequence): the pair never goes back.
AcceptMonotonic == [][gen' > gen \/ (gen' = gen /\ accSeq' >= accSeq)]_vars

TypeOK ==
    /\ crUID \in 0..MaxUID /\ nextUID \in 1..(MaxUID + 1)
    /\ recUID \in 0..MaxRec /\ nextRec \in 1..(MaxRec + 1)
    /\ durableSeq \in 0..MaxSeq /\ crSeq \in 0..MaxSeq
    /\ health \in BOOLEAN /\ hv \in Nat /\ flips \in 0..MaxFlips
    /\ pc \in [Emitters -> {"idle", "observed", "reserved"}]
    /\ learned \in [Emitters -> 0..MaxRec]
    /\ view \in [Emitters -> [rec : 0..MaxRec, seq : 0..MaxSeq]]
    /\ res \in [Emitters -> [rec : 0..MaxRec, seq : 0..MaxSeq]]
    /\ emitted \in 0..MaxSeq
    /\ \A m \in msgs : m.uid \in 1..MaxUID /\ m.rec \in 1..MaxRec /\ m.seq \in 1..MaxSeq
                        /\ m.replaces \in 0..MaxRec
    /\ bound \in 0..MaxUID /\ retired \subseteq 1..MaxUID
    /\ boundRec \in 0..MaxRec /\ retiredRec \subseteq 1..MaxRec
    /\ accUID \in 0..MaxUID /\ accRec \in 0..MaxRec /\ accReady \in BOOLEAN
    /\ accSeq \in 0..MaxSeq /\ gen \in Nat /\ regressed \in BOOLEAN
=============================================================================
