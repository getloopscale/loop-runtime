--------------------------- MODULE StatusVersion ---------------------------
(***************************************************************************)
(* The status of one environment in one cell, ordered by a version the     *)
(* outbox keeps (#1094, phase 5 of #1062). It replaces StatusBinding and   *)
(* StatusEmission: no status record in the cell, no bound pair, no rebind. *)
(*                                                                         *)
(* The outbox keeps, for the environment in the cell, the key of the last  *)
(* acknowledged apply (epoch and revision; the revision stands for the     *)
(* snapshot digest too), the last accepted status and a version that grows *)
(* with every change of either. An emitter asks the outbox for the version,*)
(* reads the release after that, and sends the observation with the        *)
(* version. The outbox accepts it only while the version is still current *)
(* (compare and set) and the observation is of the acknowledged key; an    *)
(* accepted change moves the version on. An observation equal to the       *)
(* accepted status changes nothing, so the version only moves when the     *)
(* cell or the key changes.                                                *)
(*                                                                         *)
(* Why the version orders observations across releases deleted and created *)
(* again: an observation is read after its version was handed out. If any *)
(* other change was accepted since, the version moved and the observation  *)
(* is refused; its emitter reads again, and a release deleted before that  *)
(* read is not seen, since a UID never comes back. No order between UIDs   *)
(* is needed.                                                              *)
(*                                                                         *)
(* Actors. The outbox (Issue, Ack, Receive, GetVersion's answer). The cell *)
(* agent: the elected one and the one that lost its lease both emit, and   *)
(* either can write an apply it holds. The tenant controller writes the    *)
(* namespace's parameter (SyncParam). Anyone with access to the cell can   *)
(* delete the release, or create it again from an apply it saw, within the *)
(* admission policy: the epoch of the parameter, and a higher revision for *)
(* a changed spec in place.                                                *)
(*                                                                         *)
(* Steps and failures: a status can be lost, duplicated, delayed past any  *)
(* other step and received out of order; an emitter can stop between any  *)
(* two of its steps. The model does not tie the apply's write to its       *)
(* acknowledgement beyond the read-back: the outbox acknowledges a pending *)
(* apply that an agent read back in the cell, and AckAttempt.tla checks    *)
(* the attempt that carries it.                                            *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxUID,            \* bound on creations of the release
    MaxApply,          \* bound on applies the outbox issues
    MaxEpoch,          \* bound on placement epochs
    MaxFlips,          \* bound on changes of the release's health
    MaxDrops,          \* bound on lost statuses (H1)
    MaxInFlight,       \* bound on statuses in flight at once
    CheckVersion,      \* the outbox accepts a status only at the current version
    CheckRevision,     \* ... only of the acknowledged revision
    CheckEpoch,        \* ... only of the acknowledged epoch
    CheckReadAfter,    \* the emitter reads the release after it got the version
    CheckResend,       \* the emitter sends its observation again, changed or not
    Certify,           \* model the certification of ACTIVE (plan section 4.4)
    CheckActUID,       \* activation wants the UID the acknowledgement read back
    CheckActGeneration,\* ... a Ready condition with observedGeneration = generation
    CheckActFresh,     \* ... an observation read after the certification request
    CheckReactivate,   \* every acknowledged apply can be activated, not only the first
    TrackAge           \* keep the ghost hv for NeverOlder (off in liveness checks)

Emitters == {"leader", "old"}
AllGuards == CheckVersion /\ CheckRevision /\ CheckEpoch /\ CheckReadAfter

\* The release: its UID, key, Ready condition (h) with its observedGeneration
\* (og), its generation (gen), and, as a ghost, the revision the condition was
\* computed for (hrev).
NoRel == [uid |-> 0, ep |-> 0, rev |-> 0, h |-> FALSE, gen |-> 0, og |-> 0, hrev |-> 0]
\* An observation adds two ghosts: when the release was read (at) and which
\* certification request was open then (rq); base is the version the outbox
\* accepted it at.
NoStatus == [uid |-> 0, ep |-> 0, rev |-> 0, h |-> FALSE, gen |-> 0, og |-> 0,
             hrev |-> 0, at |-> 0, rq |-> 0, base |-> 0]
Content(o) == [uid |-> o.uid, ep |-> o.ep, rev |-> o.rev, h |-> o.h, gen |-> o.gen, og |-> o.og]

VARIABLES
    rel,       \* cell: the release (uid 0: none)
    nextUID,   \* cell: next UID; UIDs never come back
    hv,        \* ghost: counts changes of the release, to order observations
    flips,     \* cell: health changes so far
    paramEp,   \* cell: the epoch the namespace's parameter authorizes
    seen,      \* cell: the keys some agent could write (applies it saw)
    cmd,       \* outbox: the current apply [ep, rev, state]
    applies,   \* outbox: applies issued
    apiEpoch,  \* outbox: the epoch of the placement
    ackedEp,   \* outbox: the acknowledged key
    ackedRev,
    cert,      \* outbox: the UID the ack read back, the certification request
               \* (req: its number, 0 when none is open; reqVer: the version it
               \* moved to) and, as a ghost, what the activation saw (act)
    ver,       \* outbox: the version
    st,        \* outbox: the accepted status
    em,        \* agents: each emitter's step [phase, ver, obs]
    msgs,      \* statuses in flight [ver, obs]
    drops,     \* statuses lost so far
    readBack   \* agents: the key some agent read back in the cell, for the ack

vars == <<rel, nextUID, hv, flips, paramEp, seen, cmd, applies, apiEpoch,
          ackedEp, ackedRev, cert, ver, st, em, msgs, drops, readBack>>

NoAct == [uid |-> 0, ackedUID |-> 0, hrev |-> 0, rev |-> 0, rq |-> 0, req |-> 0]
\* acts counts activations, as a ghost for the mutant without-reactivation.
NoCert == [uid |-> 0, req |-> 0, reqs |-> 0, reqVer |-> 0, act |-> NoAct, acts |-> 0]
Idle == [phase |-> "idle", ver |-> 0, obs |-> NoStatus, sent |-> NoStatus]
\* An emitter starts over keeping what it last sent (tracked for the mutant
\* without CheckResend only, which sends an observation once).
Again(e) == [Idle EXCEPT !.sent = IF CheckResend THEN NoStatus ELSE e.sent]

Init ==
    /\ rel = NoRel /\ nextUID = 1 /\ hv = 0 /\ flips = 0
    /\ paramEp = 1 /\ seen = {}
    /\ cmd = [ep |-> 0, rev |-> 0, state |-> "none"] /\ applies = 0 /\ apiEpoch = 1
    /\ ackedEp = 0 /\ ackedRev = 0 /\ ver = 0 /\ st = NoStatus
    /\ cert = NoCert
    /\ em = [g \in Emitters |-> Idle] /\ msgs = {} /\ drops = 0
    /\ readBack = [ep |-> 0, rev |-> 0, uid |-> 0]

Observe == [uid |-> rel.uid, ep |-> rel.ep, rev |-> rel.rev, h |-> rel.h, gen |-> rel.gen,
            og |-> rel.og, hrev |-> rel.hrev, at |-> hv, rq |-> cert.req, base |-> 0]
\* The ghost moves with every change of the release, when it is tracked.
Aged == hv' = IF TrackAge THEN hv + 1 ELSE hv

-----------------------------------------------------------------------------
\* The outbox.

\* A new apply: a new revision in the same epoch, the same revision placed in a
\* new epoch (a move back to this cell keeps the revision), or both. It
\* supersedes a pending one.
Issue ==
    /\ applies < MaxApply
    /\ \E e \in {apiEpoch, apiEpoch + 1} \cap 1..MaxEpoch, r \in {cmd.rev, cmd.rev + 1} :
        /\ (e # apiEpoch \/ r # cmd.rev) /\ r >= 1
        /\ cmd' = [ep |-> e, rev |-> r, state |-> "pending"]
        /\ apiEpoch' = e
        /\ seen' = seen \cup {[ep |-> e, rev |-> r]}
    /\ applies' = applies + 1
    /\ cert' = [cert EXCEPT !.req = 0, !.act = NoAct]  \* a new intention
    /\ UNCHANGED <<rel, nextUID, hv, flips, paramEp, ackedEp, ackedRev, ver, st, em, msgs, drops, readBack>>

\* The acknowledgement of the pending apply some agent read back. It moves the
\* key and the version, and drops the status of the old key.
Ack ==
    /\ cmd.state = "pending" /\ readBack.ep = cmd.ep /\ readBack.rev = cmd.rev
    /\ cmd' = [cmd EXCEPT !.state = "acked"]
    /\ ackedEp' = cmd.ep /\ ackedRev' = cmd.rev
    /\ cert' = [cert EXCEPT !.uid = readBack.uid, !.req = 0]
    /\ ver' = ver + 1 /\ st' = NoStatus
    /\ UNCHANGED <<rel, nextUID, hv, flips, paramEp, seen, applies, apiEpoch, em, msgs, drops, readBack>>

OfAckedKey(o) ==
    /\ ackedEp # 0
    /\ CheckEpoch => o.ep = ackedEp
    /\ IF CheckRevision THEN o.rev = ackedRev ELSE o.rev <= ackedRev

\* The outbox receives a status. Accepted at the current version, of the
\* acknowledged key, and different from the accepted status: it is stored and
\* the version moves. Anything else changes nothing in the outbox.
Receive(m) ==
    /\ m \in msgs
    /\ msgs' = msgs \ {m}
    /\ IF /\ CheckVersion => m.ver = ver
          /\ OfAckedKey(m.obs)
          \* a change, or the same observation read after the open request when
          \* the stored one is older than it (the certification wants a fresh one)
          /\ Content(m.obs) # Content(st) \/ st.base < cert.reqVer
       THEN /\ st' = [m.obs EXCEPT !.base = m.ver] /\ ver' = ver + 1
       ELSE UNCHANGED <<st, ver>>
    /\ UNCHANGED <<rel, nextUID, hv, flips, paramEp, seen, cmd, applies, apiEpoch,
                   ackedEp, ackedRev, cert, em, drops, readBack>>

Drop(m) ==
    /\ m \in msgs /\ drops < MaxDrops
    /\ msgs' = msgs \ {m} /\ drops' = drops + 1
    /\ UNCHANGED <<rel, nextUID, hv, flips, paramEp, seen, cmd, applies, apiEpoch,
                   ackedEp, ackedRev, cert, ver, st, em, readBack>>

-----------------------------------------------------------------------------
\* The emitters. With CheckReadAfter: get the version, read the release, send.
\* The mutant reads first and gets the version after.

\* Everything an emitter's step leaves alone.
EmFrame == UNCHANGED <<rel, nextUID, hv, flips, paramEp, seen, cmd, applies, apiEpoch,
                       ackedEp, ackedRev, cert, ver, st, drops, readBack>>

GetVersion(g) ==
    /\ \/ /\ CheckReadAfter /\ em[g].phase = "idle"
          /\ em' = [em EXCEPT ![g] = [@ EXCEPT !.phase = "version", !.ver = ver]]
       \/ /\ ~CheckReadAfter /\ em[g].phase = "read"
          /\ em' = [em EXCEPT ![g] = [@ EXCEPT !.phase = "ready", !.ver = ver]]
    /\ UNCHANGED msgs /\ EmFrame

Read(g) ==
    /\ rel.uid # 0
    /\ \/ /\ CheckReadAfter /\ em[g].phase = "version"
          /\ em' = [em EXCEPT ![g] = [@ EXCEPT !.phase = "ready", !.obs = Observe]]
       \/ /\ ~CheckReadAfter /\ em[g].phase = "idle"
          /\ em' = [em EXCEPT ![g] = [@ EXCEPT !.phase = "read", !.obs = Observe]]
    /\ UNCHANGED msgs /\ EmFrame

\* Sending puts the status in flight and starts over. An emitter can send the
\* same status again later only by reading again.
Send(g) ==
    /\ em[g].phase = "ready" /\ Cardinality(msgs) < MaxInFlight
    /\ CheckResend \/ Content(em[g].obs) # Content(em[g].sent)
    /\ msgs' = msgs \cup {[ver |-> em[g].ver, obs |-> em[g].obs]}
    /\ em' = [em EXCEPT ![g] = Again([@ EXCEPT !.sent = em[g].obs])]
    /\ EmFrame

\* The agent that lost its lease stops between any two steps and starts over.
\* The elected agent's steps always run to the send (H2). An elected agent that
\* stops is, for the outbox, an agent that lost its lease: its process may still
\* finish any step later, which is what "old" does, and the agent elected next
\* starts from the first step. This holds in the code when the reporter runs
\* only under the manager's leader election, the lease runs out once its holder
\* stops renewing it, and each report gets the version again instead of keeping
\* one from an earlier report. In the mutant without CheckResend the elected
\* agent drops an observation it already sent.
Restart(g) ==
    /\ em[g].phase # "idle"
    /\ \/ g = "old"
       \/ ~CheckResend /\ em[g].phase = "ready" /\ Content(em[g].obs) = Content(em[g].sent)
    /\ em' = [em EXCEPT ![g] = Again(@)]
    /\ UNCHANGED msgs /\ EmFrame

EmitterStep(g) == GetVersion(g) \/ Read(g) \/ Send(g) \/ Restart(g)

-----------------------------------------------------------------------------
\* The cell.

Admitted(k) == k.ep = paramEp
Gen1 == IF Certify THEN 1 ELSE 0

\* An agent writes the pending apply over the release, or creates it. In place,
\* the admission policy wants a higher revision for a changed spec.
Write ==
    /\ cmd.state = "pending" /\ Admitted(cmd)
    /\ IF rel.uid = 0
       THEN /\ nextUID <= MaxUID
            /\ rel' = [NoRel EXCEPT !.uid = nextUID, !.ep = cmd.ep, !.rev = cmd.rev, !.gen = Gen1]
            /\ nextUID' = nextUID + 1
       ELSE /\ cmd.rev > rel.rev
            \* the Ready condition stays as the operator last wrote it, for the
            \* previous generation, until the operator reconciles the new one
            /\ rel' = IF Certify THEN [rel EXCEPT !.ep = cmd.ep, !.rev = cmd.rev, !.gen = rel.gen + 1]
                                 ELSE [rel EXCEPT !.ep = cmd.ep, !.rev = cmd.rev, !.h = FALSE]
            /\ UNCHANGED nextUID
    /\ Aged
    /\ UNCHANGED <<flips, paramEp, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, cert, ver, st, em, msgs, drops, readBack>>

\* An agent reads the release back for the pending apply.
ReadBack ==
    /\ cmd.state = "pending" /\ rel.uid # 0
    /\ rel.ep = cmd.ep /\ rel.rev = cmd.rev
    /\ readBack' = [ep |-> rel.ep, rev |-> rel.rev, uid |-> rel.uid]
    /\ UNCHANGED <<rel, nextUID, hv, flips, paramEp, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, cert, ver, st, em, msgs, drops>>

\* Anyone deletes the release, or creates it again from any apply it saw that
\* the parameter admits: a stale apply too.
Delete ==
    /\ rel.uid # 0 /\ rel' = NoRel /\ Aged
    /\ UNCHANGED <<nextUID, flips, paramEp, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, cert, ver, st, em, msgs, drops, readBack>>

Recreate ==
    /\ rel.uid = 0 /\ nextUID <= MaxUID
    /\ \E k \in seen :
        /\ Admitted(k)
        /\ rel' = [NoRel EXCEPT !.uid = nextUID, !.ep = k.ep, !.rev = k.rev, !.gen = Gen1]
    /\ nextUID' = nextUID + 1 /\ Aged
    /\ UNCHANGED <<flips, paramEp, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, cert, ver, st, em, msgs, drops, readBack>>

Flip ==
    /\ rel.uid # 0 /\ flips < MaxFlips
    /\ rel' = [rel EXCEPT !.h = ~rel.h] /\ flips' = flips + 1 /\ Aged
    /\ UNCHANGED <<nextUID, paramEp, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, cert, ver, st, em, msgs, drops, readBack>>

\* The tenant controller writes the parameter from the placement.
SyncParam ==
    /\ paramEp # apiEpoch /\ paramEp' = apiEpoch
    /\ UNCHANGED <<rel, nextUID, hv, flips, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, cert, ver, st, em, msgs, drops, readBack>>

\* The cell operator reconciles the release's generation and writes its Ready
\* condition for it.
Reconcile ==
    /\ Certify /\ rel.uid # 0 /\ rel.og # rel.gen
    /\ rel' = [rel EXCEPT !.og = rel.gen, !.hrev = rel.rev, !.h = TRUE] /\ Aged
    /\ UNCHANGED <<nextUID, flips, paramEp, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, cert, ver, st, em, msgs, drops, readBack>>

\* The outbox asks for a certification of the acknowledged apply. The request
\* moves the version, so every status accepted after it was read after it.
Request ==
    /\ Certify /\ cmd.state = "acked" /\ cert.req = 0 /\ cert.act = NoAct
    /\ cert' = [cert EXCEPT !.req = cert.reqs + 1, !.reqs = cert.reqs + 1, !.reqVer = ver + 1]
    /\ ver' = ver + 1
    /\ UNCHANGED <<rel, nextUID, hv, flips, paramEp, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, st, em, msgs, drops, readBack>>

\* The activation, in one transaction: the request is open, and the accepted
\* status is of the UID the acknowledgement read back, Ready for its current
\* generation, and accepted from a version handed out after the request.
Activate ==
    /\ Certify /\ cmd.state = "acked" /\ cert.req # 0 /\ cert.act = NoAct
    /\ st.uid # 0 /\ st.h
    /\ CheckActUID => st.uid = cert.uid
    /\ CheckActGeneration => st.og = st.gen
    /\ CheckActFresh => st.base >= cert.reqVer
    /\ ~CheckReactivate => cert.acts = 0
    /\ cert' = [cert EXCEPT !.acts = cert.acts + 1, !.act = [uid |-> st.uid, ackedUID |-> cert.uid, hrev |-> st.hrev,
                                     rev |-> ackedRev, rq |-> st.rq, req |-> cert.req]]
    /\ UNCHANGED <<rel, nextUID, hv, flips, paramEp, seen, cmd, applies, apiEpoch, ackedEp, ackedRev, ver, st, em, msgs, drops, readBack>>

Next ==
    \/ Request \/ Activate \/ Reconcile
    \/ Issue \/ Ack \/ \E m \in msgs : Receive(m) \/ Drop(m)
    \/ \E g \in Emitters : EmitterStep(g)
    \/ Write \/ ReadBack \/ Delete \/ Recreate \/ Flip \/ SyncParam

SafetySpec == Init /\ [][Next]_vars

\* H1. The outbox receives what is in flight (weak fairness); at most MaxDrops
\*     statuses are lost.
\* H2. The elected agent keeps emitting: it gets the version, reads and sends
\*     (weak fairness), and does not stop in between.
\* H3. The tenant controller follows the placement, the cell operator
\*     reconciles, and the outbox requests and activates when it can (weak
\*     fairness).
\* The cell's own changes (writes, deletions, health) are finite by the bounds
\* and get no fairness, nor does the agent that lost its lease.
Fairness ==
    /\ WF_vars(\E m \in msgs : Receive(m))
    /\ WF_vars(GetVersion("leader")) /\ WF_vars(Read("leader")) /\ WF_vars(Send("leader"))
    /\ WF_vars(SyncParam)
    /\ WF_vars(Reconcile) /\ WF_vars(Request) /\ WF_vars(Activate)

LiveSpec == SafetySpec /\ Fairness

-----------------------------------------------------------------------------
\* Properties.

\* An accepted status describes the acknowledged key: no status of an apply
\* that is pending, superseded, of another epoch or of an older revision.
AcceptedOfAckedKey == st.uid # 0 => st.ep = ackedEp /\ st.rev = ackedRev

\* The accepted status never goes back to an older observation of the cell.
NeverOlder == [][st.uid # 0 /\ st'.uid # 0 => st'.at >= st.at]_vars

\* The cell is heard: once the release of the acknowledged key stays, the
\* accepted status ends up equal to it.
Stable == rel.uid # 0 /\ rel.ep = ackedEp /\ rel.rev = ackedRev /\ cmd.state = "acked"
Heard == Content(st) = Content(Observe)
LatestHeard == <>[]Stable => <>[]Heard

\* An activation saw the UID the acknowledgement read back.
ActivatedOnAckedUID == cert.act # NoAct => cert.act.uid = cert.act.ackedUID
\* ... a Ready condition computed for the acknowledged revision.
ActivatedOnCurrentRevision == cert.act # NoAct => cert.act.hrev = cert.act.rev
\* ... an observation read while its own request was open.
ActivatedOnFreshObservation == cert.act # NoAct => cert.act.rq = cert.act.req

\* An acknowledged release that stays healthy, under the UID the acknowledgement
\* read back, is activated.
Activatable == Stable /\ rel.uid = cert.uid /\ rel.h /\ rel.og = rel.gen
\* The activation that holds in the end is of the last intention: an earlier
\* activation, which the next Issue drops, does not count.
ActivatedEventually == <>[]Activatable => <>[](cert.act # NoAct)
\* The property before the second review of #1256, which an earlier activation met:
\* the mutant without-reactivation passes it and violates ActivatedEventually.
ActivatedOnce == <>[]Activatable => <>(cert.act # NoAct)

TypeOK ==
    /\ rel.uid \in 0..MaxUID /\ nextUID \in 1..MaxUID + 1
    /\ ver \in Nat /\ drops \in 0..MaxDrops /\ applies \in 0..MaxApply
    /\ \A g \in Emitters : em[g].phase \in {"idle", "version", "read", "ready"}
=============================================================================
