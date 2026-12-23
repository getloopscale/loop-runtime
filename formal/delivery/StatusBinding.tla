---------------------------- MODULE StatusBinding ----------------------------
(***************************************************************************)
(* Status sequence and binding of one environment in one cell (#1094,      *)
(* phase 5 of #1062; plan section 4.3).                                    *)
(*                                                                         *)
(* The cell holds the environment's EnvironmentRelease (the resource) and  *)
(* a durable record outside it that counts the statuses. Both can be       *)
(* deleted and created again, one at a time, and each creation gets a new  *)
(* UID that never comes back. Two agents of the cell work at once: the     *)
(* elected one and the one that lost its lease. An agent of another cell   *)
(* talks to the same API.                                                  *)
(*                                                                         *)
(* A status (resource UID, record UID, sequence, observation) is emitted   *)
(* here in one atomic step. StatusEmission.tla checks the real emitters    *)
(* (two agents, a reservation conditional on the record read, a status     *)
(* sent only if its observation still holds) and proves what this module  *)
(* relies on: a sequence of a record is reserved once, and statuses are    *)
(* ordered as their observations. A status that is sent is linearized at   *)
(* its reservation: the conditional update fixes the record live then, and *)
(* the validation fixes the observation as unchanged from before the       *)
(* reservation to after it. Messages may be delayed, so sending later is   *)
(* the same as emitting then and delivering later.                         *)
(*                                                                         *)
(* The API is the only authority of the binding. It binds a pair (resource *)
(* UID, record UID) only through the acknowledgement of a command of the   *)
(* outbox: an apply or a rebind. A claim of a command is an attempt with   *)
(* an identity of its own; the acknowledgement counts only under the       *)
(* command's current attempt, and carries what the agent read back, one    *)
(* read for the resource and one for the record, after it took that       *)
(* attempt. Only an agent of the command's cell claims it. Every command   *)
(* carries the binding generation its acknowledgement sets. The API        *)
(* accepts a status only of the bound pair, with a sequence above the last *)
(* one accepted, and orders accepted statuses by (generation, sequence).   *)
(* A status of a pair that is not bound is refused, and the API issues a   *)
(* rebind of that pair when no command is pending. A rebind's              *)
(* acknowledgement binds what was read back, and retires what it replaces  *)
(* and whatever of the rebind's pair it did not find live.                 *)
(*                                                                         *)
(* Every status and every acknowledgement ever sent stays deliverable, in  *)
(* any order, more than once.                                              *)
(*                                                                         *)
(* The cell's registration of the environment is an actor too: the tenant *)
(* controller moves its epoch to the API's placement, and it can run       *)
(* ahead of the outbox or record a tombstone (deleted up to an epoch)      *)
(* while the release still lives. A release carries the epoch it was       *)
(* written for, and so does every status. The agent refuses an apply the   *)
(* registration no longer authorizes; it acknowledges a rebind in any      *)
(* epoch, because a rebind binds identities only. The emitter reports      *)
(* every live release, whatever the registration says. The API accepts a   *)
(* status only of the key it last acknowledged, and a status of an epoch   *)
(* it never placed is stale: it issues nothing.                            *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    MaxUID,              \* bound on creations of the resource
    MaxRec,              \* bound on creations of the record
    MaxSeq,              \* statuses emitted per resource, record, health and binding
    MaxFlips,            \* bound on changes of the resource's health
    MaxApply,            \* bound on apply commands (new revisions, repairs)
    MaxClaims,           \* claims any agent may take; past it only the elected agent claims
    MaxFail,             \* bound on commands that end without an acknowledgement
    Leader,              \* the elected agent of the cell
    OldLeader,           \* the agent of the cell that lost its lease
    Foreign,             \* an agent of another cell
    CheckDurableSeq,     \* the sequence lives in the record, not in the resource
    CheckBoundUID,       \* a status is accepted only from the bound resource UID
    CheckRecordMatch,    \* a status is accepted only from the bound record
    CheckRebindRequest,  \* a status of a pair not bound makes the API issue a rebind
    CheckNoPending,      \* a rebind is issued only when no command is pending
    AttemptGuarded,      \* kinds whose acknowledgement needs the current attempt
    HolderGuarded,       \* kinds whose acknowledgement needs at least the pending command and its holder
    CellGuarded,         \* kinds an agent claims only in its own cell
    CheckReadAfterClaim, \* what an acknowledgement binds was read after its attempt began
    CheckInvalidate,     \* a new binding forgets what was accepted
    MaxEpoch,            \* bound on epochs, of the API's placement and of the registration
    RegistrationMoves,   \* the registration can run ahead of the API and record a tombstone
    CheckEmitAlways,     \* the emitter reports a release whatever the registration says
    CheckRebindAnyEpoch, \* the agent acknowledges a rebind in any epoch
    CheckStaleEpoch,     \* a status of an epoch the API never placed issues no command
    CheckRebindReadEpoch, \* a rebind binds only a release of its own epoch
    CheckWriteRefusal,   \* a write the admission policy refuses ends the attempt
    Reduce               \* drop what can never act again (see Tidy); only with ReducibleGuards

\* Reduce needs every guard that decides when an attempt stops being current. The
\* write refusal only ends an attempt sooner, and the epoch read back only decides
\* whether a current attempt may acknowledge, so their mutants keep the reduction.
ReducibleGuards ==
    /\ CheckDurableSeq /\ CheckBoundUID /\ CheckRecordMatch /\ CheckRebindRequest
    /\ CheckNoPending /\ CheckReadAfterClaim /\ CheckInvalidate
    /\ AttemptGuarded = {"apply", "rebind"} /\ HolderGuarded = {"apply", "rebind"}
    /\ CellGuarded = {"apply", "rebind"}
    /\ CheckEmitAlways /\ CheckRebindAnyEpoch /\ CheckStaleEpoch
ASSUME Reduce => ReducibleGuards

Agents == {Leader, OldLeader, Foreign}
CellOf(g) == IF g = Foreign THEN "other" ELSE "this"
ForeignUID == MaxUID + 1     \* the other cell's resource and record: UIDs are
ForeignRec == MaxRec + 1     \* unique across cells

VARIABLES
    crUID, nextUID,      \* cell: the resource's UID (0 when absent), the next one
    recUID, nextRec,     \* cell: the record's UID (0 when absent), the next one
    durableSeq,          \* cell: the record's count
    crSeq,               \* cell: what a counter kept in the resource would hold
    health, hv, flips,   \* cell: the resource's health, the version of what is observed
    budget,              \* cell: statuses left under this resource, record, health and binding
    msgs,                \* every status ever sent
    cmd,                 \* outbox: the environment's command in this cell
    nextClaim, applies, fails,
    held, rb,            \* agents: the attempt each holds, what each read back
    acks,                \* every acknowledgement ever sent
    bound, boundRec,     \* API: the bound pair (0 before the first acknowledgement)
    retired, retiredRec, \* API: what was bound and replaced, or found gone
    gen,                 \* API: the binding generation
    accSeq, accUID, accRec, accReady, accHv, \* API: the last accepted status
    hiHv, regressed,     \* ghost: newest observation accepted per resource; an older one accepted
    staleAck,            \* ghost: an acknowledgement counted outside the current attempt
    crEp,                \* cell: the epoch the resource was written for
    regEpoch, tomb,      \* registration: the epoch it authorizes, deleted up to (0: no tombstone)
    apiEpoch,            \* API: the placement's epoch; each epoch up to it had an apply
    ackedEp,             \* API: the epoch of the key the cell last acknowledged (an apply's)
    refusals,            \* ghost: commands the agent ended because of the registration
    staleRebind,         \* ghost: a rebind issued for a status of an epoch never placed
    boundEp,             \* ghost: the epoch of the release the bound pair was read from
    leaderMismatch,      \* ghost: the elected agent gave back a rebind of another epoch
    paramEp              \* cell: the epoch of the namespace's CellEnvironment (0: none)

cellVars == <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, hv, flips>>
emitVars == <<budget, msgs>>
cmdVars == <<cmd, nextClaim, applies, fails, held, rb, acks>>
apiVars == <<bound, boundRec, retired, retiredRec, gen,
             accSeq, accUID, accRec, accReady, accHv, hiHv, regressed, staleAck>>
epochVars == <<crEp, regEpoch, tomb, apiEpoch, ackedEp, refusals, staleRebind, boundEp, leaderMismatch, paramEp>>
vars == <<cellVars, emitVars, cmdVars, apiVars, epochVars>>

Counter == IF CheckDurableSeq THEN durableSeq ELSE crSeq
NoCmd == [id |-> 0, kind |-> "none", gen |-> 0, state |-> "none", claim |-> 0,
          holder |-> "none", cell |-> "this", uid |-> 0, rec |-> 0, ep |-> 0]
NoHeld == [claim |-> 0, cmd |-> 0, gen |-> 0, kind |-> "none", uid |-> 0, rec |-> 0, ep |-> 0, ok |-> "none"]
NoRb == [claim |-> 0, uid |-> 0, rec |-> 0, ep |-> 0]
Pending == cmd.state = "pending"

\* With Reduce, a state keeps only what can still have an effect, which keeps the
\* state space small. It disables steps of an agent on an attempt that is no longer
\* current (its reads, and an acknowledgement the API would refuse), and nothing
\* else, so every step of the API, the outbox and the cell stays as it was.
\* status-binding-unreduced and status-binding-liveness-unreduced check the same
\* model without it. An attempt is alive while it is the pending command's current
\* one: attempt identities only grow, so one that is not current never counts
\* again, and an agent that holds it can only send an acknowledgement that is
\* refused. A status is dead once its UID or record is retired (the bound pair is
\* never retired, so it is never accepted, and no rebind is issued for it), or once
\* it is of the bound pair at or below the accepted sequence (if the pair changes,
\* the part that changes is retired).
AliveAttempt(c, claim) == c.state = "pending" /\ c.claim # 0 /\ c.claim = claim
TidyAgents(c, h, r, A) ==
    /\ held' = [g \in Agents |-> IF Reduce /\ ~AliveAttempt(c, h[g].claim) THEN NoHeld ELSE h[g]]
    /\ rb' = [g \in Agents |-> IF Reduce /\ ~AliveAttempt(c, h[g].claim) THEN NoRb ELSE r[g]]
    /\ acks' = IF Reduce THEN {a \in A : AliveAttempt(c, a.claim)} ELSE A
DeadStatus(m, ret, retR, u, k, s) ==
    m.uid \in ret \/ m.rec \in retR \/ (m.uid = u /\ m.rec = k /\ m.seq <= s)
TidyStatuses(M, ret, retR, u, k, s) ==
    msgs' = IF Reduce THEN {m \in M : ~DeadStatus(m, ret, retR, u, k, s)} ELSE M

Init ==
    /\ crUID = 0 /\ nextUID = 1 /\ recUID = 0 /\ nextRec = 1
    /\ durableSeq = 0 /\ crSeq = 0 /\ health = FALSE /\ hv = 0 /\ flips = 0
    /\ budget = MaxSeq /\ msgs = {}
    /\ cmd = NoCmd /\ nextClaim = 1 /\ applies = 0 /\ fails = 0
    /\ held = [g \in Agents |-> NoHeld] /\ rb = [g \in Agents |-> NoRb] /\ acks = {}
    /\ bound = 0 /\ boundRec = 0 /\ retired = {} /\ retiredRec = {} /\ gen = 0
    /\ accSeq = 0 /\ accUID = 0 /\ accRec = 0 /\ accReady = FALSE /\ accHv = 0
    /\ hiHv = [u \in 1..MaxUID |-> 0] /\ regressed = FALSE /\ staleAck = FALSE
    /\ crEp = 0 /\ regEpoch = 1 /\ tomb = 0 /\ apiEpoch = 1 /\ ackedEp = 0
    /\ refusals = 0 /\ staleRebind = FALSE /\ boundEp = 0 /\ leaderMismatch = FALSE
    /\ paramEp = 1

-----------------------------------------------------------------------------
(* The cell, and anyone with access to it. *)

\* The resource is created: by the agent applying a command, or by anyone. The
\* model does not tie the creation to a command; only an acknowledgement binds.
Create ==
    /\ crUID = 0 /\ nextUID <= MaxUID /\ paramEp # 0
    /\ crUID' = nextUID /\ nextUID' = nextUID + 1 /\ crSeq' = 0
    /\ health' = FALSE /\ hv' = hv + 1 /\ budget' = MaxSeq
    /\ crEp' = paramEp \* the admission policy holds a release to the parameter's epoch
    /\ UNCHANGED <<recUID, nextRec, durableSeq, flips, msgs>>
    /\ UNCHANGED <<cmdVars, apiVars>>
    /\ UNCHANGED <<regEpoch, tomb, apiEpoch, ackedEp, refusals, staleRebind, boundEp, leaderMismatch, paramEp>>

ExternalDelete ==
    /\ crUID # 0 /\ crUID' = 0 /\ hv' = hv + 1
    /\ UNCHANGED <<nextUID, recUID, nextRec, durableSeq, crSeq, health, flips>>
    /\ UNCHANGED <<emitVars, cmdVars, apiVars>>
    /\ UNCHANGED epochVars

\* The health changes. hv counts every change of what an emitter observes, as the
\* resource's resourceVersion does in the code: it never comes back to a value it
\* had, so a validation that compares it has no ABA.
Flip ==
    /\ crUID # 0 /\ flips < MaxFlips
    /\ health' = ~health /\ hv' = hv + 1 /\ flips' = flips + 1 /\ budget' = MaxSeq
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, msgs>>
    /\ UNCHANGED <<cmdVars, apiVars>>
    /\ UNCHANGED epochVars

\* An agent creates the record when there is none; it starts at 0.
CreateRecord ==
    /\ recUID = 0 /\ nextRec <= MaxRec
    /\ recUID' = nextRec /\ nextRec' = nextRec + 1 /\ durableSeq' = 0
    /\ budget' = MaxSeq
    /\ UNCHANGED <<crUID, nextUID, crSeq, health, hv, flips, msgs>>
    /\ UNCHANGED <<cmdVars, apiVars>>
    /\ UNCHANGED epochVars

DeleteRecord ==
    /\ recUID # 0 /\ recUID' = 0
    /\ UNCHANGED <<crUID, nextUID, nextRec, durableSeq, crSeq, health, hv, flips>>
    /\ UNCHANGED <<emitVars, cmdVars, apiVars>>
    /\ UNCHANGED epochVars

-----------------------------------------------------------------------------
(* Emission, atomic here (StatusEmission.tla). *)

\* An agent of the cell reserves the next sequence in the live record and sends a
\* status of what it observes now.
\* The mutant without CheckEmitAlways reports only a release the registration still
\* authorizes (no tombstone over its epoch, and the registration's epoch).
Emit ==
    /\ crUID # 0 /\ recUID # 0 /\ budget > 0
    /\ CheckEmitAlways \/ (tomb < crEp /\ crEp = regEpoch)
    /\ LET s == IF CheckDurableSeq THEN durableSeq + 1 ELSE crSeq + 1
       IN /\ durableSeq' = IF CheckDurableSeq THEN s ELSE durableSeq
          /\ crSeq' = IF CheckDurableSeq THEN crSeq ELSE s
          /\ msgs' = msgs \cup {[uid |-> crUID, rec |-> recUID, seq |-> s, ready |-> health, hv |-> hv, ep |-> crEp]}
    /\ budget' = budget - 1
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, health, hv, flips>>
    /\ UNCHANGED <<cmdVars, apiVars, epochVars>>

-----------------------------------------------------------------------------
(* The registration, written by the tenant controller. *)

\* It moves to the API's placement (H4 below: eventually).
CatchUp ==
    /\ regEpoch < apiEpoch /\ regEpoch' = regEpoch + 1
    /\ UNCHANGED <<cellVars, emitVars, cmdVars, apiVars>>
    /\ UNCHANGED <<crEp, tomb, apiEpoch, ackedEp, refusals, staleRebind, boundEp, leaderMismatch, paramEp>>

\* It runs ahead of the outbox: an epoch the API has not placed yet, or never will.
RunAhead ==
    /\ RegistrationMoves /\ regEpoch < MaxEpoch /\ regEpoch' = regEpoch + 1
    /\ UNCHANGED <<cellVars, emitVars, cmdVars, apiVars>>
    /\ UNCHANGED <<crEp, tomb, apiEpoch, ackedEp, refusals, staleRebind, boundEp, leaderMismatch, paramEp>>

\* It records the environment deleted up to its epoch, while the release still lives.
Tombstone ==
    /\ RegistrationMoves /\ tomb < regEpoch /\ tomb' = regEpoch
    /\ UNCHANGED <<cellVars, emitVars, cmdVars, apiVars>>
    /\ UNCHANGED <<crEp, regEpoch, apiEpoch, ackedEp, refusals, staleRebind, boundEp, leaderMismatch, paramEp>>

-----------------------------------------------------------------------------
(* The outbox and the agents' commands (AckAttempt, reduced to what binds). *)

NewCommand(kind, u, k, e) ==
    [id |-> cmd.id + 1, kind |-> kind, gen |-> gen + 1, state |-> "pending", claim |-> 0,
     holder |-> "none", cell |-> "this", uid |-> u, rec |-> k, ep |-> e]

\* A new revision, or the repair sweep, issues an apply at the placement's epoch, or
\* places the environment at the next epoch. It supersedes the pending command,
\* whatever its kind.
IssueApply ==
    /\ applies < MaxApply
    /\ \E e \in {apiEpoch, apiEpoch + 1} \cap 1..MaxEpoch :
        /\ cmd' = NewCommand("apply", 0, 0, e)
        /\ apiEpoch' = e
    /\ TidyAgents(cmd', held, rb, acks)
    /\ applies' = applies + 1
    /\ UNCHANGED <<nextClaim, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>
    /\ UNCHANGED <<crEp, regEpoch, tomb, ackedEp, refusals, staleRebind, boundEp, leaderMismatch, paramEp>>

\* An agent claims the pending command: a new attempt with a new identity. Only an
\* agent of the command's cell, for the kinds in CellGuarded: the gateway takes the
\* cell from the agent's certificate. Past MaxClaims attempts only the elected
\* agent claims (H2 below). An attempt the agent held before and did not
\* acknowledge is dropped; one it acknowledged stays in flight in acks.
\*
\* The registration refuses a command under its tombstone, or of an epoch it left
\* (Agent.target fails it). It refuses an apply; the mutant without CheckRebindAnyEpoch
\* refuses a rebind the same way.
EpochRefused(h) ==
    /\ h.kind = "apply" \/ ~CheckRebindAnyEpoch
    /\ tomb >= h.ep \/ h.ep < regEpoch
Decided(h) == [h EXCEPT !.ok = IF EpochRefused(h) THEN "refused" ELSE "approved"]
\*
\* A claim starts an attempt, and the agent reads the registration once for it
\* (Agent.target) and keeps what it decided (ok): "refused" can only be refused,
\* "approved" only written and acknowledged. A later change of the registration
\* reaches the attempt through the admission policy, which refuses the write
\* (WriteRefused, WriteFailed); a new claim reads the registration again.
\* The claim and the read are one step here. Nothing the agent does comes between
\* them, and a change of the registration in between can be moved before the claim:
\* the claim does not read the tombstone, and the registration's epoch only grows,
\* so the claim stays enabled. An apply of an epoch the registration has not reached
\* is given back at once (RetryNotRegistered), which changes nothing here, so it is
\* not claimed.
Claim(g) ==
    /\ Pending /\ cmd.claim = 0
    /\ cmd.kind \in CellGuarded => CellOf(g) = cmd.cell
    /\ nextClaim <= MaxClaims \/ g = Leader
    /\ cmd.kind = "apply" => cmd.ep <= regEpoch
    /\ cmd' = [cmd EXCEPT !.claim = nextClaim, !.holder = g]
    /\ LET h == [claim |-> nextClaim, cmd |-> cmd.id, gen |-> cmd.gen,
                 kind |-> cmd.kind, uid |-> cmd.uid, rec |-> cmd.rec, ep |-> cmd.ep, ok |-> "none"]
       IN TidyAgents(cmd', [held EXCEPT ![g] = Decided(h)], rb, acks)
    /\ nextClaim' = nextClaim + 1
    /\ UNCHANGED <<applies, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars, epochVars>>

\* The attempt's lease runs out. Past MaxClaims attempts the elected agent's
\* attempt no longer runs out (H2 below).
Expire ==
    /\ Pending /\ cmd.claim # 0
    /\ nextClaim <= MaxClaims \/ cmd.holder # Leader
    /\ cmd' = [cmd EXCEPT !.claim = 0, !.holder = "none"]
    /\ TidyAgents(cmd', held, rb, acks)
    /\ UNCHANGED <<nextClaim, applies, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars, epochVars>>

LiveUID(g) == IF CellOf(g) = "this" THEN crUID ELSE ForeignUID
LiveRec(g) == IF CellOf(g) = "this" THEN recUID ELSE ForeignRec
LiveEp(g) == IF CellOf(g) = "this" THEN crEp ELSE held[g].ep

\* What an agent read back, tagged with the attempt it held when it read; a read
\* under another attempt starts over.
Reread(g, field, v) ==
    rb' = [rb EXCEPT ![g] = IF rb[g].claim = held[g].claim
                            THEN [rb[g] EXCEPT ![field] = v]
                            ELSE [NoRb EXCEPT !.claim = held[g].claim, ![field] = v]]

\* The resource's read carries the epoch it was written for.
RereadResource(g) ==
    rb' = [rb EXCEPT ![g] = IF rb[g].claim = held[g].claim
                            THEN [rb[g] EXCEPT !.uid = LiveUID(g), !.ep = LiveEp(g)]
                            ELSE [NoRb EXCEPT !.claim = held[g].claim, !.uid = LiveUID(g), !.ep = LiveEp(g)]]

\* The agent reads back its cell's resource, and in another step its record, in
\* either order, while it holds an attempt. Two reads, not one: the pair need not
\* have existed at once.
ReadResource(g) ==
    /\ held[g] # NoHeld /\ LiveUID(g) # 0 /\ RereadResource(g)
    /\ UNCHANGED <<cmd, nextClaim, applies, fails, held, acks>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars, epochVars>>

ReadRecord(g) ==
    /\ held[g] # NoHeld /\ LiveRec(g) # 0 /\ Reread(g, "rec", LiveRec(g))
    /\ UNCHANGED <<cmd, nextClaim, applies, fails, held, acks>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars, epochVars>>

\* The agent writes the approved apply's spec over a release of an older epoch. The
\* admission policy admits it when the namespace's parameter is at the apply's epoch:
\* a change of what is observed.
AgentWrite(g) ==
    /\ held[g].kind = "apply" /\ held[g].ok = "approved" /\ Pending /\ cmd.claim = held[g].claim
    /\ crUID # 0 /\ crEp < held[g].ep /\ paramEp = held[g].ep
    /\ crEp' = held[g].ep /\ hv' = hv + 1 /\ budget' = MaxSeq
    /\ UNCHANGED <<crUID, nextUID, recUID, nextRec, durableSeq, crSeq, health, flips, msgs>>
    /\ UNCHANGED <<cmdVars, apiVars>>
    /\ UNCHANGED <<regEpoch, tomb, apiEpoch, ackedEp, refusals, staleRebind, boundEp, leaderMismatch, paramEp>>

\* The admission policy refuses the write of an approved apply: the parameter is at
\* another epoch (403), and the agent gives the command back with RetryRefused. The
\* next claim reads the registration again. Past MaxClaims attempts the elected agent
\* gives it back only once the parameter has settled on what the registration says
\* (H4), since its next claim then refuses the apply; before that it keeps the attempt
\* and waits.
Settled == paramEp = IF tomb >= regEpoch THEN 0 ELSE regEpoch
WriteRefused(g) ==
    /\ CheckWriteRefusal
    /\ held[g].kind = "apply" /\ held[g].ok = "approved" /\ Pending /\ cmd.claim = held[g].claim
    /\ crUID # 0 /\ crEp < held[g].ep /\ paramEp # held[g].ep /\ paramEp # 0
    /\ nextClaim <= MaxClaims \/ cmd.holder # Leader \/ Settled
    /\ cmd' = [cmd EXCEPT !.claim = 0, !.holder = "none"]
    /\ TidyAgents(cmd', [held EXCEPT ![g] = NoHeld], rb, acks)
    /\ UNCHANGED <<nextClaim, applies, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars, epochVars>>

\* The namespace has no parameter: the API server answers 422 and the agent fails the
\* apply at once (#1245). Nothing is bound.
WriteFailed(g) ==
    /\ CheckWriteRefusal
    /\ held[g].kind = "apply" /\ held[g].ok = "approved" /\ Pending /\ cmd.claim = held[g].claim
    /\ crUID # 0 /\ crEp < held[g].ep /\ paramEp = 0
    /\ cmd' = [cmd EXCEPT !.state = "failed", !.claim = 0, !.holder = "none"]
    /\ TidyAgents(cmd', [held EXCEPT ![g] = NoHeld], rb, acks)
    /\ refusals' = refusals + 1
    /\ UNCHANGED <<nextClaim, applies, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>
    /\ UNCHANGED <<crEp, regEpoch, tomb, apiEpoch, ackedEp, staleRebind, boundEp, leaderMismatch, paramEp>>

\* The tenant controller writes the namespace's parameter from the registration
\* (EnvironmentRegistration.ParameterFor): none under a tombstone that covers the
\* registration's epoch. H4: it eventually does.
SyncParam ==
    /\ ~Settled
    /\ paramEp' = IF tomb >= regEpoch THEN 0 ELSE regEpoch
    /\ UNCHANGED <<cellVars, emitVars, cmdVars, apiVars>>
    /\ UNCHANGED <<crEp, regEpoch, tomb, apiEpoch, ackedEp, refusals, staleRebind, boundEp, leaderMismatch>>

\* The agent fails the command the registration refused when it took it. The outbox
\* fences this by the current attempt. Nothing is bound.
Refuse(g) ==
    /\ held[g] # NoHeld /\ held[g].ok = "refused"
    /\ Pending /\ cmd.claim = held[g].claim
    /\ cmd' = [cmd EXCEPT !.state = "failed", !.claim = 0, !.holder = "none"]
    /\ TidyAgents(cmd', [held EXCEPT ![g] = NoHeld], rb, acks)
    /\ refusals' = refusals + 1
    /\ UNCHANGED <<nextClaim, applies, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>
    /\ UNCHANGED <<crEp, regEpoch, tomb, apiEpoch, ackedEp, staleRebind, boundEp, leaderMismatch, paramEp>>

\* A rebind that read back a release of another epoch than its own is given back
\* (CheckRebindReadEpoch, readBackIdentity): the release was written again after the
\* status that issued the rebind, maybe at an epoch the API never placed here. It stays
\* pending until an apply supersedes it, the one that places the release's epoch if the
\* API ever does. Failing it instead would let every status of the acknowledged epoch
\* issue another rebind that fails the same way. Past MaxClaims attempts the elected
\* agent keeps it, as for Expire: giving it back and claiming it again changes nothing.
Mismatch(g) ==
    /\ CheckRebindReadEpoch
    /\ held[g].kind = "rebind" /\ rb[g].claim = held[g].claim /\ rb[g].uid # 0 /\ rb[g].ep # held[g].ep
    /\ Pending /\ cmd.claim = held[g].claim
    /\ nextClaim <= MaxClaims \/ cmd.holder # Leader
    /\ cmd' = [cmd EXCEPT !.claim = 0, !.holder = "none"]
    /\ TidyAgents(cmd', [held EXCEPT ![g] = NoHeld], rb, acks)
    /\ leaderMismatch' = (leaderMismatch \/ g = Leader)
    /\ UNCHANGED <<nextClaim, applies, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>
    /\ UNCHANGED <<crEp, regEpoch, tomb, apiEpoch, ackedEp, refusals, staleRebind, boundEp, paramEp>>

\* The agent acknowledges its attempt with what it read back. With
\* CheckReadAfterClaim, both reads were taken under that attempt.
\* An apply is acknowledged only with the release read back at its key (the agent's
\* readBack); a rebind only with a release of its own epoch, the key the API last
\* acknowledged (CheckRebindReadEpoch), whatever its revision. The registration is not
\* read again: a tombstone that came after the claim does not stop the acknowledgement.
SendAck(g) ==
    /\ held[g] # NoHeld /\ held[g].ok = "approved" /\ rb[g].uid # 0 /\ rb[g].rec # 0
    /\ CheckReadAfterClaim => rb[g].claim = held[g].claim
    /\ (held[g].kind = "apply" \/ CheckRebindReadEpoch) => rb[g].ep = held[g].ep
    /\ TidyAgents(cmd, [held EXCEPT ![g] = NoHeld], [rb EXCEPT ![g] = NoRb],
                  acks \cup {[claim |-> held[g].claim, cmd |-> held[g].cmd, gen |-> held[g].gen, agent |-> g,
                              kind |-> held[g].kind, tuid |-> held[g].uid, trec |-> held[g].rec,
                              uid |-> rb[g].uid, rec |-> rb[g].rec, ep |-> held[g].ep, rep |-> rb[g].ep]})
    /\ UNCHANGED <<cmd, nextClaim, applies, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars, epochVars>>

\* The agent ends its attempt without an acknowledgement: the command failed or is
\* blocked. The outbox fences this by the current attempt too. Nothing is bound.
Fail(g) ==
    /\ fails < MaxFail /\ held[g] # NoHeld
    /\ Pending /\ cmd.claim = held[g].claim
    /\ cmd' = [cmd EXCEPT !.state = "failed", !.claim = 0, !.holder = "none"]
    /\ TidyAgents(cmd', [held EXCEPT ![g] = NoHeld], rb, acks)
    /\ fails' = fails + 1
    /\ UNCHANGED <<nextClaim, applies>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars, epochVars>>

Forget ==
    IF CheckInvalidate
    THEN accUID' = 0 /\ accRec' = 0 /\ accReady' = FALSE /\ accHv' = 0
    ELSE UNCHANGED <<accUID, accRec, accReady, accHv>>

Current(a) == Pending /\ cmd.claim = a.claim

\* An acknowledgement reaches the API. For the kinds in AttemptGuarded it counts
\* only under the command's current attempt. The mutants drop that to any attempt
\* of the pending command by the agent that holds it now (HolderGuarded), or to
\* any command at all. It binds what was read back at the command's
\* generation, retires what that replaces, and, for a rebind, retires what of the
\* rebind's pair it did not find live: that was read after the status that named
\* it, and a resource or record that is gone never comes back.
Ack(a) ==
    /\ IF a.kind \in AttemptGuarded THEN Current(a)
       ELSE IF a.kind \in HolderGuarded THEN Pending /\ cmd.id = a.cmd /\ cmd.holder = a.agent
       ELSE TRUE
    /\ LET u == a.uid
           k == a.rec
           goneU == IF a.kind = "rebind" /\ a.tuid # u THEN {a.tuid} ELSE {}
           goneK == IF a.kind = "rebind" /\ a.trec # k THEN {a.trec} ELSE {}
       IN /\ bound' = u /\ boundRec' = k /\ gen' = a.gen
          /\ retired' = retired \cup goneU \cup (IF bound # 0 /\ u # bound THEN {bound} ELSE {})
          /\ retiredRec' = retiredRec \cup goneK \cup (IF boundRec # 0 /\ k # boundRec THEN {boundRec} ELSE {})
          /\ accSeq' = IF k # boundRec THEN 0 ELSE accSeq
          /\ IF u # bound \/ k # boundRec THEN Forget ELSE UNCHANGED <<accUID, accRec, accReady, accHv>>
          /\ TidyStatuses(msgs, retired', retiredRec', u, k, accSeq')
    /\ staleAck' = (staleAck \/ ~Current(a))
    /\ cmd' = [cmd EXCEPT !.state = "done", !.claim = 0, !.holder = "none"]
    /\ TidyAgents(cmd', held, rb, acks)
    /\ budget' = MaxSeq
    /\ ackedEp' = IF a.kind = "apply" THEN a.ep ELSE ackedEp \* a rebind carries the acknowledged key
    /\ boundEp' = a.rep
    /\ UNCHANGED <<nextClaim, applies, fails, hiHv, regressed>>
    /\ UNCHANGED cellVars
    /\ UNCHANGED <<crEp, regEpoch, tomb, apiEpoch, refusals, staleRebind, leaderMismatch, paramEp>>

-----------------------------------------------------------------------------
(* The API's handling of statuses. *)

\* Only a status of the key the cell last acknowledged (the outbox compares the key's
\* apply, its digest and the acknowledged epoch).
Receive(m) ==
    /\ m.seq > accSeq
    /\ m.ep = ackedEp
    /\ CheckBoundUID => m.uid = bound
    /\ CheckRecordMatch => m.rec = boundRec
    /\ accSeq' = m.seq /\ accUID' = m.uid /\ accRec' = m.rec /\ accReady' = m.ready /\ accHv' = m.hv
    /\ regressed' = (regressed \/ m.hv < hiHv[m.uid])
    /\ hiHv' = [hiHv EXCEPT ![m.uid] = IF m.hv > @ THEN m.hv ELSE @]
    /\ TidyStatuses(msgs, retired, retiredRec, bound, boundRec, m.seq)
    /\ UNCHANGED <<bound, boundRec, retired, retiredRec, gen, staleAck, budget>>
    /\ UNCHANGED <<cellVars, cmdVars, epochVars>>

\* A status of a pair that is not bound, where neither UID is retired, is refused,
\* and the API issues a rebind of that pair with a new generation, unless a command
\* is pending: a pending apply keeps its intent, and its acknowledgement binds too.
\* The refusal and the new command are one transaction. A status of an epoch the API
\* never placed is stale and issues nothing (CheckStaleEpoch). The rebind carries the
\* key the cell last acknowledged.
RequestRebind(m) ==
    /\ CheckRebindRequest
    /\ bound # 0 /\ (m.uid # bound \/ m.rec # boundRec)
    /\ m.uid \notin retired /\ m.rec \notin retiredRec
    /\ CheckNoPending => ~Pending
    /\ CheckStaleEpoch => m.ep <= apiEpoch
    /\ cmd' = NewCommand("rebind", m.uid, m.rec, ackedEp)
    /\ staleRebind' = (staleRebind \/ m.ep > apiEpoch)
    /\ TidyAgents(cmd', held, rb, acks)
    /\ UNCHANGED <<nextClaim, applies, fails>>
    /\ UNCHANGED <<cellVars, emitVars, apiVars>>
    /\ UNCHANGED <<crEp, regEpoch, tomb, apiEpoch, ackedEp, refusals, boundEp, leaderMismatch, paramEp>>

Next ==
    \/ Create \/ ExternalDelete \/ Flip \/ CreateRecord \/ DeleteRecord \/ Emit
    \/ CatchUp \/ RunAhead \/ Tombstone \/ SyncParam
    \/ IssueApply \/ Expire
    \/ \E g \in Agents : Claim(g) \/ ReadResource(g) \/ ReadRecord(g) \/ SendAck(g) \/ Fail(g)
                       \/ AgentWrite(g) \/ WriteRefused(g) \/ WriteFailed(g)
                       \/ Refuse(g) \/ Mismatch(g)
    \/ \E a \in acks : Ack(a)
    \/ \E m \in msgs : Receive(m) \/ RequestRebind(m)

SafetySpec == Init /\ [][Next]_vars

\* Fairness hypotheses. LatestHeard was checked under these; nothing is claimed
\* without them.
\*  H1. The API keeps serving: a status it can accept, a rebind it can issue and an
\*      acknowledgement it can count are eventually handled (weak fairness). In the
\*      code: the gateway and the outbox redeliver.
\*  H2. Attempts end: an attempt not acknowledged runs out (weak fairness of
\*      Expire), and eventually the elected agent's attempt lasts long enough for
\*      it to read back and acknowledge: past MaxClaims attempts, only it claims
\*      and its attempt does not run out. In the code: the claim's lease is longer
\*      than the agent's work on one command, once the agent is healthy.
\*  H3. The elected agent keeps working: its claim, reads and acknowledgement,
\*      enabled again and again, are eventually taken (strong fairness); it emits,
\*      and creates the record when there is none (weak fairness). Commands end
\*      without an acknowledgement at most MaxFail times. The agent keeps sending
\*      its newest status, even when nothing changed, so a status of the live pair
\*      refused by the API is sent again (the model keeps every status
\*      deliverable). It reports every live release, whatever the registration
\*      says, and writes an apply, or refuses one the registration does not
\*      authorize, once it holds it; a write the admission policy refuses, it
\*      gives back or fails (weak fairness). The agent that lost its
\*      lease, the other cell's agent and anyone with access to the cell get no
\*      fairness.
\*  H4. The registration catches up with the API's placement, and the tenant
\*      controller writes the namespace's parameter from it (weak fairness of
\*      CatchUp and SyncParam). Running ahead and the tombstone get no fairness.
Fairness ==
    /\ WF_vars(\E m \in msgs : Receive(m))
    /\ WF_vars(\E m \in msgs : RequestRebind(m))
    /\ WF_vars(\E a \in acks : Ack(a))
    /\ WF_vars(Expire)
    /\ WF_vars(CreateRecord) /\ WF_vars(Emit)
    /\ SF_vars(Claim(Leader)) /\ SF_vars(ReadResource(Leader)) /\ SF_vars(ReadRecord(Leader))
    /\ SF_vars(SendAck(Leader)) /\ SF_vars(AgentWrite(Leader)) /\ WF_vars(Refuse(Leader))
    /\ WF_vars(WriteRefused(Leader)) /\ WF_vars(WriteFailed(Leader))
    /\ WF_vars(Mismatch(Leader))
    /\ WF_vars(CatchUp) /\ WF_vars(SyncParam)

LiveSpec == SafetySpec /\ Fairness

-----------------------------------------------------------------------------
(* Properties. *)

\* What the API accepted last came from the pair it has bound.
AcceptedFromBoundPair == accUID # 0 => (accUID = bound /\ accRec = boundRec)

\* Nothing replaced or found gone is bound again or accepted. No guard of its own:
\* each command is issued after the last acknowledgement, and its reads follow its
\* attempt, so what an acknowledgement binds was live after anything bound before,
\* and UIDs only grow. The API keeps refusing retired UIDs anyway.
NoRetiredRebound == bound \notin retired /\ boundRec \notin retiredRec
NoRetiredAccepted == accUID # 0 => (accUID \notin retired /\ accRec \notin retiredRec)

\* What lives in the cell is never retired.
LiveNeverRetired == crUID \notin retired /\ recUID \notin retiredRec

\* The API never binds another cell's resource or record.
NoForeignBinding == bound \in 0..MaxUID /\ boundRec \in 0..MaxRec

\* Every acknowledgement that counted came under the command's current attempt.
AckUnderCurrentAttempt == ~staleAck

\* While the bound pair is live, the count the next status is reserved from is at
\* or above what the API accepted, so that status can be heard.
BoundIncarnationAudible ==
    (crUID # 0 /\ crUID = bound /\ recUID # 0 /\ recUID = boundRec) => Counter >= accSeq

\* The API never accepts an observation of a resource older than one it accepted.
NoRegressAccepted == ~regressed

\* Accepted statuses are ordered by (generation, sequence).
AcceptMonotonic == [][gen' > gen \/ (gen' = gen /\ accSeq' >= accSeq)]_vars

\* A binding, by an apply or a rebind, never lowers the generation.
GenNeverRegresses == [][gen' >= gen]_vars

\* A pending apply ends only by its acknowledgement, its failure or a newer apply:
\* a rebind never takes its place.
ApplyKept == [][(Pending /\ cmd.kind = "apply" /\ cmd'.id # cmd.id) => cmd'.kind = "apply"]_vars

\* Under H1 to H4: once anything was bound and the health stopped changing, while a
\* resource and a record live in the cell and the resource is of the key the cell
\* last acknowledged, the API comes to accept a status of that pair with the
\* observation the cell holds now, unless the pair or the resource's key changes
\* first. This covers a lost record, two records replaced in a row, a recreated
\* resource and commands that fail, with no command other than the rebind a refusal
\* issues, and a registration that moved on or recorded a tombstone meanwhile.
LatestHeard ==
    \A u \in 1..MaxUID, k \in 1..MaxRec :
        (crUID = u /\ recUID = k /\ bound # 0 /\ flips = MaxFlips /\ crEp = ackedEp)
            ~> ((accUID = u /\ accRec = k /\ accHv = hv) \/ crUID # u \/ recUID # k \/ crEp # ackedEp)

\* The agent ends a command because of the registration at most once per apply: a
\* rebind is acknowledged in any epoch, so no chain of rebinds, each refused, follows
\* a status the registration no longer authorizes.
EpochRefusalsBounded == refusals <= MaxApply

\* A status of an epoch the API never placed issues no command.
NoRebindFromUnplacedEpoch == ~staleRebind

\* The bound pair was read from a release of the epoch the API last acknowledged, so a
\* rebind never binds a release written again at an epoch the API did not place.
BoundOfAcknowledgedEpoch == bound # 0 => boundEp = ackedEp

\* A witness, not a property: status-binding-registration-mismatch expects it violated,
\* which shows the elected agent does give a rebind of another epoch back, so its
\* fairness in H3 is not met trivially.
NoLeaderMismatch == ~leaderMismatch

TypeOK ==
    /\ crUID \in 0..MaxUID /\ nextUID \in 1..(MaxUID + 1)
    /\ recUID \in 0..MaxRec /\ nextRec \in 1..(MaxRec + 1)
    /\ health \in BOOLEAN /\ flips \in 0..MaxFlips /\ budget \in 0..MaxSeq
    /\ \A m \in msgs : m.uid \in 1..MaxUID /\ m.rec \in 1..MaxRec
    /\ cmd.kind \in {"none", "apply", "rebind"} /\ cmd.state \in {"none", "pending", "done", "failed"}
    /\ cmd.holder \in Agents \cup {"none"} /\ applies \in 0..MaxApply /\ fails \in 0..MaxFail
    /\ bound \in 0..(MaxUID + 1) /\ boundRec \in 0..(MaxRec + 1)
    /\ retired \subseteq 0..(MaxUID + 1) /\ retiredRec \subseteq 0..(MaxRec + 1)
    /\ accUID \in 0..(MaxUID + 1) /\ accRec \in 0..(MaxRec + 1) /\ accReady \in BOOLEAN
    /\ regressed \in BOOLEAN /\ staleAck \in BOOLEAN
    /\ crEp \in 0..MaxEpoch /\ regEpoch \in 1..MaxEpoch /\ tomb \in 0..MaxEpoch
    /\ apiEpoch \in 1..MaxEpoch /\ ackedEp \in 0..MaxEpoch /\ staleRebind \in BOOLEAN
    /\ boundEp \in 0..MaxEpoch /\ leaderMismatch \in BOOLEAN /\ paramEp \in 0..MaxEpoch
=============================================================================
