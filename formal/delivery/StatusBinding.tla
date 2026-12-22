---------------------------- MODULE StatusBinding ----------------------------
(***************************************************************************)
(* Status sequence and binding of one environment in one cell (#1094,      *)
(* phase 5 of #1062; plan section 4.3).                                    *)
(*                                                                         *)
(* The cell holds the environment's EnvironmentRelease (the resource) and  *)
(* a durable record outside it that counts the statuses. Both can be       *)
(* deleted and created again, and each creation gets a new UID. Two agents *)
(* of the cell may emit at once: the elected one and the one that lost its *)
(* lease. An agent of another cell talks to the same API.                  *)
(*                                                                         *)
(* A status (resource UID, record UID, sequence, observation) is emitted   *)
(* here in one atomic step. StatusEmission.tla checks the real emitters    *)
(* (two agents, a reservation conditional on the record read, a status     *)
(* sent only if its observation still holds) and proves the two things     *)
(* this module relies on: a sequence of a record is reserved once, and     *)
(* statuses are ordered as their observations. An atomic emission has     *)
(* both by construction.                                                   *)
(*                                                                         *)
(* The API is the only authority of the binding. It binds a pair (resource *)
(* UID, record UID) only through the acknowledgement of a command of the   *)
(* outbox, under the command's current claim, by an agent of the command's *)
(* cell, with what that agent read back after it took the claim. Every     *)
(* command carries the binding generation its acknowledgement sets. Any    *)
(* acknowledgement binds: of an apply or of a rebind. The API accepts a    *)
(* status only of the bound pair, with a sequence above the last one       *)
(* accepted, and orders accepted statuses by (generation, sequence). A     *)
(* status of a pair that is not bound is refused, and the API issues a     *)
(* rebind command with a new generation if no command is pending, once per *)
(* pair. A new binding retires what it replaces for good; a new record   *)
(* starts its count again.                                                 *)
(*                                                                         *)
(* Every status ever sent stays deliverable, in any order, more than once. *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    MaxUID,              \* bound on creations of the resource
    MaxRec,              \* bound on creations of the record
    MaxSeq,              \* statuses emitted per resource, record and binding
    MaxFlips,            \* bound on changes of the resource's health
    MaxApply,            \* bound on apply commands (new revisions, repairs)
    Leader,              \* the elected agent of the cell
    OldLeader,           \* the agent of the cell that lost its lease
    Foreign,             \* an agent of another cell
    CheckDurableSeq,     \* the sequence lives in the record, not in the resource
    CheckBoundUID,       \* a status is accepted only from the bound resource UID
    CheckRecordMatch,    \* a status is accepted only from the bound record
    CheckRebindRequest,  \* a status of a pair not bound makes the API issue a rebind
    ClaimGuarded,        \* kinds whose acknowledgement counts only under the current claim
    CellGuarded,         \* kinds an agent claims only in its own cell
    CheckReadAfterClaim, \* what an acknowledgement binds was read after the claim
    CheckInvalidate      \* a new binding forgets what was accepted

Agents == {Leader, OldLeader, Foreign}
CellOf(g) == IF g = Foreign THEN "other" ELSE "this"
ForeignUID == MaxUID + 1     \* the other cell's resource and record: UIDs are
ForeignRec == MaxRec + 1     \* unique across cells
\* A record's count stays below this: MaxSeq per resource, record and binding, and a
\* record sees at most MaxUID resources and MaxApply + MaxUID * MaxRec bindings.
SeqLimit == MaxSeq * (1 + MaxUID + MaxApply + MaxUID * MaxRec)

VARIABLES
    crUID, nextUID,      \* cell: the resource's UID (0 when absent), the next one
    recUID, nextRec,     \* cell: the record's UID (0 when absent), the next one
    durableSeq,          \* cell: the record's count
    crSeq,               \* cell: what a counter kept in the resource would hold
    health, hv, flips,   \* cell: the resource's health and its version
    budget,              \* cell: statuses left under this resource, record and binding
    msgs,                \* every status ever sent
    cmd, applies,        \* outbox: the environment's command in this cell, apply commands issued
    held, rb,            \* agents: the claim each holds, what each read back under it
    bound, boundRec,     \* API: the bound pair (0 before the first acknowledgement)
    retired, retiredRec, \* API: what was bound and replaced
    requested,           \* API: pairs it issued a rebind for
    gen,                 \* API: the binding generation
    accSeq, accUID, accRec, accReady, \* API: the last accepted status (UIDs 0 after a new binding)
    hiHv, regressed      \* ghost: newest observation accepted per resource; an older one accepted

cellVars == <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, hv, flips>>
emitVars == <<budget, msgs>>
cmdVars == <<cmd, applies, held, rb>>
apiVars == <<bound, boundRec, retired, retiredRec, requested, gen,
             accSeq, accUID, accRec, accReady, hiHv, regressed>>
vars == <<cellVars, emitVars, cmdVars, apiVars>>

Created == 1..(nextUID - 1)
CreatedRec == 1..(nextRec - 1)
Counter == IF CheckDurableSeq THEN durableSeq ELSE crSeq
NoCmd == [id |-> 0, kind |-> "none", gen |-> 0, state |-> "none", holder |-> "none", cell |-> "this"]
NoHeld == [id |-> 0, gen |-> 0, kind |-> "none"]
NoRb == [id |-> 0, uid |-> 0, rec |-> 0]
Pending == cmd.state = "pending"

\* With the guards on, a status the API can never accept again is dropped: one of
\* the bound record at or below the accepted sequence, or one of a retired UID or
\* record. This only removes steps the guards refuse, so it changes no behavior
\* and keeps the state space small; with a guard off, every status stays.
Pruning == CheckBoundUID /\ CheckRecordMatch

Init ==
    /\ crUID = 0 /\ nextUID = 1 /\ recUID = 0 /\ nextRec = 1
    /\ durableSeq = 0 /\ crSeq = 0 /\ health = FALSE /\ hv = 0 /\ flips = 0
    /\ budget = MaxSeq /\ msgs = {}
    /\ cmd = NoCmd /\ applies = 0
    /\ held = [g \in Agents |-> NoHeld] /\ rb = [g \in Agents |-> NoRb]
    /\ bound = 0 /\ boundRec = 0 /\ retired = {} /\ retiredRec = {} /\ requested = {}
    /\ gen = 0 /\ accSeq = 0 /\ accUID = 0 /\ accRec = 0 /\ accReady = FALSE
    /\ hiHv = [u \in 1..MaxUID |-> 0] /\ regressed = FALSE

-----------------------------------------------------------------------------
(* The cell, and anyone with access to it. *)

\* The agent creates the resource, under an apply command; a creation gets a new UID.
Create ==
    /\ crUID = 0 /\ nextUID <= MaxUID
    /\ crUID' = nextUID /\ nextUID' = nextUID + 1 /\ crSeq' = 0
    /\ health' = FALSE /\ hv' = hv + 1 /\ budget' = MaxSeq
    /\ UNCHANGED <<recUID, nextRec, durableSeq, flips, msgs>>
    /\ UNCHANGED <<cmdVars, apiVars>>

ExternalDelete ==
    /\ crUID # 0 /\ crUID' = 0 /\ hv' = hv + 1
    /\ UNCHANGED <<nextUID, recUID, nextRec, durableSeq, crSeq, health, flips>>
    /\ UNCHANGED <<emitVars, cmdVars, apiVars>>

Flip ==
    /\ crUID # 0 /\ flips < MaxFlips
    /\ health' = ~health /\ hv' = hv + 1 /\ flips' = flips + 1
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq>>
    /\ UNCHANGED <<emitVars, cmdVars, apiVars>>

\* An agent creates the record when there is none; it starts at 0.
CreateRecord ==
    /\ recUID = 0 /\ nextRec <= MaxRec
    /\ recUID' = nextRec /\ nextRec' = nextRec + 1 /\ durableSeq' = 0
    /\ budget' = MaxSeq
    /\ UNCHANGED <<crUID, nextUID, crSeq, health, hv, flips, msgs>>
    /\ UNCHANGED <<cmdVars, apiVars>>

DeleteRecord ==
    /\ recUID # 0 /\ recUID' = 0
    /\ UNCHANGED <<crUID, nextUID, nextRec, durableSeq, crSeq, health, hv, flips>>
    /\ UNCHANGED <<emitVars, cmdVars, apiVars>>

-----------------------------------------------------------------------------
(* Emission, atomic here (StatusEmission.tla). *)

\* An agent of the cell reserves the next sequence in the live record and sends a
\* status of what it observes now.
Emit ==
    /\ crUID # 0 /\ recUID # 0 /\ budget > 0
    /\ LET s == IF CheckDurableSeq THEN durableSeq + 1 ELSE crSeq + 1
       IN /\ durableSeq' = IF CheckDurableSeq THEN s ELSE durableSeq
          /\ crSeq' = IF CheckDurableSeq THEN crSeq ELSE s
          /\ msgs' = msgs \cup {[uid |-> crUID, rec |-> recUID, seq |-> s, ready |-> health, hv |-> hv]}
    /\ budget' = budget - 1
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, health, hv, flips>>
    /\ UNCHANGED <<cmdVars, apiVars>>

-----------------------------------------------------------------------------
(* The outbox and the agents' commands (AckAttempt, reduced to what binds). *)

\* A new revision, or the repair sweep, issues an apply. It supersedes the pending command.
IssueApply ==
    /\ applies < MaxApply
    /\ cmd' = [id |-> cmd.id + 1, kind |-> "apply", gen |-> gen + 1, state |-> "pending",
               holder |-> "none", cell |-> "this"]
    /\ applies' = applies + 1
    /\ UNCHANGED <<held, rb>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>

\* An agent claims the pending command; only an agent of its cell, for the kinds in
\* CellGuarded (both: the gateway takes the cell from the agent's certificate).
Claim(g) ==
    /\ Pending /\ cmd.holder = "none"
    /\ cmd.kind \in CellGuarded => CellOf(g) = cmd.cell
    /\ cmd' = [cmd EXCEPT !.holder = g]
    /\ held' = [held EXCEPT ![g] = [id |-> cmd.id, gen |-> cmd.gen, kind |-> cmd.kind]]
    /\ rb' = IF CheckReadAfterClaim THEN [rb EXCEPT ![g] = NoRb] ELSE rb
    /\ UNCHANGED applies
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>

\* The claim expires.
Expire ==
    /\ Pending /\ cmd.holder # "none"
    /\ cmd' = [cmd EXCEPT !.holder = "none"]
    /\ UNCHANGED <<applies, held, rb>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>

\* The agent reads back its cell's resource and record. With CheckReadAfterClaim,
\* only while it holds the claim, so what it reads is newer than any binding the
\* API made before it issued the command.
ReadBack(g) ==
    /\ CheckReadAfterClaim => (held[g] # NoHeld /\ cmd.holder = g /\ cmd.id = held[g].id)
    /\ LET u == IF CellOf(g) = "this" THEN crUID ELSE ForeignUID
           k == IF CellOf(g) = "this" THEN recUID ELSE ForeignRec
       IN /\ u # 0 /\ k # 0
          /\ rb' = [rb EXCEPT ![g] = [id |-> held[g].id, uid |-> u, rec |-> k]]
    /\ UNCHANGED <<cmd, applies, held>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>

Forget ==
    IF CheckInvalidate
    THEN accUID' = 0 /\ accRec' = 0 /\ accReady' = FALSE
    ELSE UNCHANGED <<accUID, accRec, accReady>>

\* The acknowledgement reaches the API: it binds what the agent read back, at the
\* command's generation. Any acknowledgement binds, of an apply or of a rebind.
Ack(g) ==
    /\ held[g] # NoHeld /\ rb[g] # NoRb
    /\ CheckReadAfterClaim => rb[g].id = held[g].id
    /\ held[g].kind \in ClaimGuarded => (Pending /\ cmd.holder = g /\ cmd.id = held[g].id)
    /\ LET u == rb[g].uid
           k == rb[g].rec
       IN /\ bound' = u /\ boundRec' = k /\ gen' = held[g].gen
          /\ retired' = IF bound # 0 /\ u # bound THEN retired \cup {bound} ELSE retired
          /\ retiredRec' = IF boundRec # 0 /\ k # boundRec THEN retiredRec \cup {boundRec} ELSE retiredRec
          /\ accSeq' = IF k # boundRec THEN 0 ELSE accSeq
          /\ IF u # bound \/ k # boundRec THEN Forget ELSE UNCHANGED <<accUID, accRec, accReady>>
    /\ cmd' = IF cmd.id = held[g].id THEN [cmd EXCEPT !.state = "done", !.holder = "none"] ELSE cmd
    /\ held' = [held EXCEPT ![g] = NoHeld]
    /\ budget' = MaxSeq
    /\ msgs' = IF Pruning THEN {x \in msgs : x.uid \notin retired' /\ x.rec \notin retiredRec'} ELSE msgs
    /\ UNCHANGED <<applies, rb, requested, hiHv, regressed>>
    /\ UNCHANGED cellVars

-----------------------------------------------------------------------------
(* The API's handling of statuses. *)

Accept(m) ==
    /\ accSeq' = m.seq /\ accUID' = m.uid /\ accRec' = m.rec /\ accReady' = m.ready
    /\ regressed' = (regressed \/ m.hv < hiHv[m.uid])
    /\ hiHv' = [hiHv EXCEPT ![m.uid] = IF m.hv > @ THEN m.hv ELSE @]

Receive(m) ==
    /\ m.seq > accSeq
    /\ CheckBoundUID => m.uid = bound
    /\ CheckRecordMatch => m.rec = boundRec
    /\ Accept(m)
    /\ msgs' = IF Pruning THEN {x \in msgs : x.rec # m.rec \/ x.seq > m.seq} ELSE msgs
    /\ UNCHANGED <<bound, boundRec, retired, retiredRec, requested, gen, budget>>
    /\ UNCHANGED <<cellVars, cmdVars>>

\* A status of a pair that is not bound, where neither UID is retired, is refused,
\* and the API issues a rebind with a new generation, unless a command is pending
\* (its acknowledgement binds too) or it already issued one for that pair.
RequestRebind(m) ==
    /\ CheckRebindRequest
    /\ bound # 0 /\ (m.uid # bound \/ m.rec # boundRec)
    /\ m.uid \notin retired /\ m.rec \notin retiredRec
    /\ <<m.uid, m.rec>> \notin requested
    /\ ~Pending
    /\ cmd' = [id |-> cmd.id + 1, kind |-> "rebind", gen |-> gen + 1, state |-> "pending",
               holder |-> "none", cell |-> "this"]
    /\ requested' = requested \cup {<<m.uid, m.rec>>}
    /\ UNCHANGED <<applies, held, rb>>
    /\ UNCHANGED <<bound, boundRec, retired, retiredRec, gen, accSeq, accUID, accRec, accReady, hiHv, regressed>>
    /\ UNCHANGED <<cellVars, emitVars>>

Next ==
    \/ Create \/ ExternalDelete \/ Flip \/ CreateRecord \/ DeleteRecord \/ Emit
    \/ IssueApply \/ Expire
    \/ \E g \in Agents : Claim(g) \/ ReadBack(g) \/ Ack(g)
    \/ \E m \in msgs : Receive(m) \/ RequestRebind(m)

SafetySpec == Init /\ [][Next]_vars

\* Fairness hypotheses, under which RecordAudible holds and only under them:
\*  H1. The API keeps serving: a status it can accept, or a rebind it can issue, is
\*      eventually handled (weak fairness).
\*  H2. Claims expire: a command is not held forever (weak fairness of Expire).
\*  H3. The elected agent keeps working and stops crashing: each of its command
\*      steps that is enabled again and again is eventually taken (strong
\*      fairness), and it emits and creates the record when there is none (weak
\*      fairness). The agent that lost its lease, the other cell's agent and anyone
\*      with access to the cell get no fairness.
Fairness ==
    /\ WF_vars(\E m \in msgs : Receive(m))
    /\ WF_vars(\E m \in msgs : RequestRebind(m))
    /\ WF_vars(Expire)
    /\ WF_vars(CreateRecord) /\ WF_vars(Emit)
    /\ SF_vars(Claim(Leader)) /\ SF_vars(ReadBack(Leader)) /\ SF_vars(Ack(Leader))

LiveSpec == SafetySpec /\ Fairness

\* The two agents of the cell run the same code for safety.
AgentSymmetry == Permutations({Leader, OldLeader})

-----------------------------------------------------------------------------
(* Properties. *)

\* What the API accepted last came from the pair it has bound.
AcceptedFromBoundPair == accUID # 0 => (accUID = bound /\ accRec = boundRec)

\* Nothing replaced is bound again or accepted. No guard of its own: each command
\* is issued after the last acknowledgement, and its read follows its claim, so
\* what an acknowledgement binds was live after anything bound before, and UIDs
\* only grow. The API keeps refusing a retired UID anyway (delivery_retired_uids).
NoRetiredRebound == bound \notin retired /\ boundRec \notin retiredRec
NoRetiredAccepted == accUID # 0 => (accUID \notin retired /\ accRec \notin retiredRec)

\* What lives in the cell is never retired.
LiveNeverRetired == crUID \notin retired /\ recUID \notin retiredRec

\* The API never binds another cell's resource or record.
NoForeignBinding == bound \in 0..MaxUID /\ boundRec \in 0..MaxRec

\* While the bound pair is live, the count the next status is reserved from is at
\* or above what the API accepted, so that status can be heard.
BoundIncarnationAudible ==
    (crUID # 0 /\ crUID = bound /\ recUID # 0 /\ recUID = boundRec) => Counter >= accSeq

\* The API never accepts an observation of a resource older than one it accepted.
NoRegressAccepted == ~regressed

\* Accepted statuses are ordered by (generation, sequence).
AcceptMonotonic == [][gen' > gen \/ (gen' = gen /\ accSeq' >= accSeq)]_vars

\* A binding, by an apply or a rebind, never lowers the generation. With
\* NoForeignBinding, this is what the rebind owes: it is fenced by the same
\* claim and the same cell as an apply.
GenNeverRegresses == [][gen' >= gen]_vars

\* Under H1 to H3: once anything was bound, while a resource and a record live in
\* the cell, the API comes to accept a status of that pair, unless the pair changes
\* first. This covers a lost record, two records replaced in a row and a recreated
\* resource, with no command other than the rebind a refusal issues.
Heard(u, k) == accUID = u /\ accRec = k
RecordAudible ==
    \A u \in 1..MaxUID, k \in 1..MaxRec :
        (crUID = u /\ recUID = k /\ bound # 0) ~> (Heard(u, k) \/ crUID # u \/ recUID # k)

TypeOK ==
    /\ crUID \in 0..MaxUID /\ nextUID \in 1..(MaxUID + 1)
    /\ recUID \in 0..MaxRec /\ nextRec \in 1..(MaxRec + 1)
    /\ durableSeq \in 0..SeqLimit /\ crSeq \in 0..SeqLimit
    /\ health \in BOOLEAN /\ flips \in 0..MaxFlips
    /\ budget \in 0..MaxSeq
    /\ \A m \in msgs : m.uid \in 1..MaxUID /\ m.rec \in 1..MaxRec /\ m.seq \in 1..SeqLimit
    /\ cmd.kind \in {"none", "apply", "rebind"} /\ cmd.state \in {"none", "pending", "done"}
    /\ cmd.holder \in Agents \cup {"none"} /\ applies \in 0..MaxApply
    /\ bound \in 0..(MaxUID + 1) /\ boundRec \in 0..(MaxRec + 1)
    /\ retired \subseteq 1..(MaxUID + 1) /\ retiredRec \subseteq 1..(MaxRec + 1)
    /\ requested \subseteq (1..MaxUID) \X (1..MaxRec)
    /\ accUID \in 0..(MaxUID + 1) /\ accRec \in 0..(MaxRec + 1) /\ accReady \in BOOLEAN
    /\ accSeq \in 0..SeqLimit /\ gen \in Nat /\ regressed \in BOOLEAN
=============================================================================
