--------------------------- MODULE ActivationDecision ---------------------------
(*
 The decision that ends a delivery operation of one environment: activate the
 revision, or cancel it (plan sections 4.4 and 4.7, #1094). One SQL function takes
 the decision, so activation and cancellation are two outcomes of one conditional
 step and never both win. The step also records the operation's terminal, in the
 same transaction (delivery_finish_operation, phase 6a): deploy.activated is not a
 second terminal.

 What the activation needs, at the instant of the decision:
   - an open certification request of the current intent, issued in the current
     observation session, and still valid (30 seconds from its issue by the
     database clock, abstracted as a request that Expire can close);
   - the operation in flight and its apply acknowledged;
   - the latest accepted status: of the UID the acknowledgement read back, of the
     current revision, taken in the current session, accepted from a version
     handed out after the request (StatusVersion's st.base >= reqVer), and with
     every required component present and Ready.

 Later evidence of a component that is not Ready moves an ACTIVE environment to
 DEGRADED and keeps the record of the activation.

 The third outcome of the same step is the failure on an exhausted progress
 deadline (migration delivery_progress_deadline_fail, delivery_fail_on_progress_deadline): deploy.failed.
 The deadline counts only time the cell observed for the operation (CellDeadlines,
 000105); here Count marks that it reached the budget, and only while the cell is
 up and its latest accepted status is of the operation in the current session.
 The failure needs the same: the cell observed now and its latest status of the
 operation in the current session (the decidable predicate), and that status not
 showing every component Ready: a revision that came up is the activation's,
 however long the activator took. It runs under the environment's lock with the
 other two outcomes.

 The revision of an intent may hold no component at all. Only the removal of an
 environment's last app asks for one (EmptyIntents): its activation removes the
 environment's ACTIVE pointer, and every other activation points it at the
 operation's release. An empty revision of any other kind (EmptyDeploys, a deploy a
 broken renderer left empty) is never activated: every component of it is vacuously
 Ready, so only the kind tells the two apart (CheckEmptyKind). The pointer moves in
 the step that activates (PointerWithTerminal), so no reader sees the terminal of an
 activation with the pointer of the one before.

 Abstraction. The order of statuses and their acceptance by version are
 StatusVersion.tla's (checked there, with lost statuses and a flip): here a
 status the cell sends is accepted when its session is the current one, and it
 then is the latest accepted status. A status carries one entry per component it
 reports; a component it leaves out is unknown, which is not Ready.
*)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Components,      \* the revision's required components
    MaxIntents,      \* operations of the environment, one in flight at a time
    MaxSessions,     \* observation sessions of the cell (reconnects + 1)
    MaxExpiries,     \* requests that run out of validity
    MaxFlips,        \* changes of a component's health in the cell
    MaxPartial,      \* statuses that leave a component out
    CheckValidity,   \* the request has not expired
    CheckSession,    \* the request and the status are of the current session
    CheckIntent,     \* the request is of the current intent
    CheckFresh,      \* the status was accepted from a version after the request
    CheckComponents, \* every required component is present and Ready
    CheckInFlight,   \* the decision needs the operation in flight
    AtomicTerminal,  \* the activation records the terminal in the same step
    AskAgain,        \* the activator asks again when its request is no longer valid
    Deadline,        \* the progress deadline runs and can fail the operation
    CheckObserved,   \* the failure needs the deadline's decidable predicate
    AtomicFail,      \* the failure judges and records under one lock
    CheckNotReady,   \* the failure leaves a revision its latest status shows Ready
    EmptyIntents,    \* intents whose revision is empty: the removal of the last app
    EmptyDeploys,    \* intents whose revision is empty and not a removal
    CheckEmptyKind,  \* only a removal activates an empty revision
    PointerWithTerminal \* the activation moves the ACTIVE pointer in its own step

ASSUME EmptyIntents \subseteq 1..MaxIntents /\ EmptyDeploys \subseteq 1..MaxIntents
ASSUME EmptyIntents \cap EmptyDeploys = {}

\* The components an intent's revision requires.
Required(i) == IF i \in EmptyIntents \cup EmptyDeploys THEN {} ELSE Components
\* Where the activation of intent i leaves the ACTIVE pointer.
Target(i) == IF Required(i) = {} THEN "none" ELSE "release"

States == {"absent", "ready", "not_ready"}
NoStatus == [present |-> FALSE, intent |-> 0, session |-> 0, base |-> 0,
             comps |-> [c \in Components |-> "absent"]]
NoRequest == [id |-> 0, intent |-> 0, session |-> 0, ver |-> 0, open |-> FALSE]

VARIABLES
    intent,     \* the current operation (revision intent), from 1
    op,         \* the operation's row: "inflight", "activated", "cancelled", "failed"
    finishing,  \* only without AtomicTerminal: activated, terminal not yet recorded
    acked,      \* the current intent's apply is acknowledged
    session,    \* the current observation session
    up,         \* the observation session is up
    health,     \* the cell's truth: [Components -> BOOLEAN]
    ver,        \* the outbox's status version
    st,         \* the latest accepted status
    req,        \* the open certification request (or the last one, closed)
    nreq,       \* requests issued
    expiries,   \* requests that ran out
    flips, partial,
    terminals,  \* [1..MaxIntents -> terminals recorded for that operation]
    act,        \* the record of the last activation, kept across intents
    state,      \* the environment's operational state: "pending", "active", "degraded"
    exhausted,  \* the time counted for the current operation reached the budget
    failing,    \* only without AtomicFail: judged failed, terminal not yet recorded
    failed,     \* the record of the last failure: its intent and what was observed
    pointer     \* the environment's ACTIVE pointer: the intent that set it last and where it leads

vars == <<intent, op, finishing, acked, session, up, health, ver, st, req, nreq, expiries, flips, partial,
          terminals, act, state, exhausted, failing, failed, pointer>>
deadlineVars == <<exhausted, failing, failed>>

NoAct == [intent |-> 0, req |-> NoRequest, status |-> NoStatus, session |-> 0, valid |-> FALSE]
NoFail == [intent |-> 0, observed |-> FALSE, exhausted |-> FALSE, ready |-> FALSE]

Init ==
    /\ intent = 1 /\ op = "inflight" /\ finishing = FALSE /\ acked = FALSE
    /\ session = 1 /\ up = TRUE
    /\ health = [c \in Components |-> TRUE]
    /\ ver = 0 /\ st = NoStatus /\ req = NoRequest /\ nreq = 0 /\ expiries = 0
    /\ flips = 0 /\ partial = 0
    /\ terminals = [i \in 1..MaxIntents |-> 0]
    /\ act = NoAct /\ state = "pending"
    /\ exhausted = FALSE /\ failing = FALSE /\ failed = NoFail
    \* The release an earlier deploy activated.
    /\ pointer = [by |-> 0, target |-> "release"]

Ack ==
    /\ op = "inflight" /\ ~acked
    /\ acked' = TRUE
    /\ UNCHANGED <<intent, op, finishing, session, up, health, ver, st, req, nreq, expiries, flips, partial,
                   terminals, act, state>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

\* The activator asks for a certification when it holds no request valid for the
\* current intent and session: a new request, and the version moves, so only a status
\* taken after it can certify. A lost session or a new intent closes nothing: the
\* decision compares the request's intent and session with the current ones.
Current(r) == r.open /\ r.intent = intent /\ r.session = session
\* A request is wasted only by a fault: an expiry, a lost session or a new intent. The
\* bound on requests follows from the bounds on faults, so the activator never runs
\* out of requests while it has a reason to ask.
MaxRequests == 1 + MaxExpiries + (MaxSessions - 1) + (MaxIntents - 1)
Request ==
    /\ op = "inflight" /\ acked /\ up /\ nreq < MaxRequests
    /\ IF AskAgain THEN ~Current(req) ELSE ~req.open
    /\ req' = [id |-> nreq + 1, intent |-> intent, session |-> session, ver |-> ver + 1, open |-> TRUE]
    /\ nreq' = nreq + 1 /\ ver' = ver + 1
    /\ UNCHANGED <<intent, op, finishing, acked, session, up, health, st, expiries, flips, partial, terminals, act, state>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

\* The validity runs out (30 seconds from the issue, by the database clock).
Expire ==
    /\ req.open /\ expiries < MaxExpiries
    /\ req' = [req EXCEPT !.open = FALSE] /\ expiries' = expiries + 1
    /\ UNCHANGED <<intent, op, finishing, acked, session, up, health, ver, st, nreq, flips, partial,
                   terminals, act, state>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

\* The cell reports what it observes now. Every component, or (MaxPartial) all but one.
\* A revision with no component has none to report.
Comps(left) == [c \in Components |-> IF c = left \/ c \notin Required(intent) THEN "absent"
                                     ELSE IF health[c] THEN "ready" ELSE "not_ready"]
\* As in StatusVersion (Receive), a status whose content equals the one held is
\* unchanged and moves no version, unless the one held is older than the open request.
Content(s) == <<s.intent, s.session, s.comps>>
Accept(s) ==
    /\ Content(s) # Content(st) \/ (req.open /\ st.base < req.ver)
    /\ st' = s /\ ver' = ver + 1
    \* Evidence of a component that is not Ready after the activation: DEGRADED,
    \* and the activation's record stays.
    /\ state' = IF state = "active" /\ \E c \in Components : s.comps[c] = "not_ready"
                THEN "degraded" ELSE state

Report ==
    /\ up /\ acked
    /\ \/ /\ Accept([present |-> TRUE, intent |-> intent, session |-> session, base |-> ver,
                     comps |-> Comps("none")])
          /\ UNCHANGED partial
       \/ \E left \in Components :
             /\ partial < MaxPartial /\ partial' = partial + 1
             /\ Accept([present |-> TRUE, intent |-> intent, session |-> session, base |-> ver,
                        comps |-> Comps(left)])
    /\ UNCHANGED <<intent, op, finishing, acked, session, up, health, req, nreq, expiries, flips, terminals, act>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

Flip(c) ==
    /\ flips < MaxFlips
    /\ health' = [health EXCEPT ![c] = ~health[c]] /\ flips' = flips + 1
    /\ UNCHANGED <<intent, op, finishing, acked, session, up, ver, st, req, nreq, expiries, partial, terminals, act, state>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

\* The observation session drops; the next one is a new session.
LoseSession ==
    /\ up /\ session < MaxSessions
    /\ up' = FALSE
    /\ UNCHANGED <<intent, op, finishing, acked, session, health, ver, st, req, nreq, expiries, flips, partial,
                   terminals, act, state>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

Reconnect ==
    /\ ~up
    /\ up' = TRUE /\ session' = session + 1
    /\ UNCHANGED <<intent, op, finishing, acked, health, ver, st, req, nreq, expiries, flips, partial, terminals, act, state>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

\* The guards of the one decision function, by outcome.
RequestValid ==
    /\ req.id # 0
    /\ CheckValidity => req.open
    /\ CheckIntent => req.intent = intent
    /\ CheckSession => req.session = session /\ up
StatusCertifies ==
    /\ st.present /\ st.intent = intent
    /\ CheckSession => st.session = session
    /\ CheckFresh => st.base >= req.ver
    /\ IF CheckComponents THEN \A c \in Required(intent) : st.comps[c] = "ready"
                          ELSE \A c \in Required(intent) : st.comps[c] # "not_ready"
    /\ CheckEmptyKind => (Required(intent) = {} => intent \in EmptyIntents)
Decidable == CheckInFlight => op = "inflight"

Record == [intent |-> intent, req |-> req, status |-> st, session |-> session,
           valid |-> req.open]

\* activated: the environment is ACTIVE and the operation's terminal is recorded,
\* in one transaction. Without AtomicTerminal the terminal is a second step, and the
\* operation's row says in flight until then.
Activate ==
    /\ Decidable /\ op # "activated" /\ ~finishing /\ acked /\ RequestValid /\ StatusCertifies
    /\ act' = Record /\ state' = "active"
    /\ req' = [req EXCEPT !.open = FALSE]
    /\ pointer' = IF PointerWithTerminal THEN [by |-> intent, target |-> Target(intent)] ELSE pointer
    /\ IF AtomicTerminal
          THEN /\ op' = "activated" /\ terminals' = [terminals EXCEPT ![intent] = @ + 1]
               /\ UNCHANGED finishing
          ELSE /\ finishing' = TRUE /\ UNCHANGED <<op, terminals>>
    /\ UNCHANGED <<intent, acked, session, up, health, ver, st, nreq, expiries, flips, partial>>
    /\ UNCHANGED deadlineVars

FinishActivation ==
    /\ finishing
    /\ finishing' = FALSE /\ op' = "activated"
    /\ terminals' = [terminals EXCEPT ![intent] = @ + 1]
    /\ UNCHANGED <<intent, acked, session, up, health, ver, st, req, nreq, expiries, flips, partial, act, state>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

\* Only without PointerWithTerminal: the pointer follows the activation in a step of its own.
MovePointer ==
    /\ ~PointerWithTerminal /\ act.intent # 0 /\ pointer.by # act.intent
    /\ pointer' = [by |-> act.intent, target |-> Target(act.intent)]
    /\ UNCHANGED <<intent, op, finishing, acked, session, up, health, ver, st, req, nreq, expiries, flips, partial,
                   terminals, act, state>>
    /\ UNCHANGED deadlineVars

\* cancelled: the same function, the other outcome. It leaves the request as it is.
Cancel ==
    /\ Decidable /\ op # "cancelled"
    /\ op' = "cancelled" /\ terminals' = [terminals EXCEPT ![intent] = @ + 1]
    /\ UNCHANGED <<intent, finishing, acked, session, up, health, ver, st, req, nreq, expiries, flips, partial, act, state>>
    /\ UNCHANGED deadlineVars
    /\ UNCHANGED pointer

\* After the terminal, a new operation: requests of the old intent no longer count.
NewIntent ==
    /\ op \in {"activated", "cancelled", "failed"} /\ ~finishing /\ ~failing /\ intent < MaxIntents
    /\ intent' = intent + 1 /\ op' = "inflight" /\ acked' = FALSE
    /\ exhausted' = FALSE
    /\ UNCHANGED <<finishing, session, up, health, ver, st, req, nreq, expiries, flips, partial, terminals, act, state,
                   failing, failed, pointer>>

\* The cell observes the operation in the current session: what the deadline counts.
ObservedForOperation == up /\ st.present /\ st.intent = intent /\ st.session = session

\* The time counted for the operation reaches the budget. It runs only on reports of
\* the operation in the current session (000105), so only while they are the latest.
Count ==
    /\ Deadline /\ op = "inflight" /\ acked /\ ~exhausted /\ ObservedForOperation
    /\ exhausted' = TRUE
    /\ UNCHANGED <<intent, op, finishing, acked, session, up, health, ver, st, req, nreq, expiries, flips, partial,
                   terminals, act, state, failing, failed, pointer>>

ShowsReady == st.present /\ st.intent = intent /\ \A c \in Required(intent) : st.comps[c] = "ready"
FailRecord == [intent |-> intent, observed |-> ObservedForOperation, exhausted |-> exhausted,
               ready |-> ShowsReady]
FailGuard ==
    /\ Decidable /\ op # "failed" /\ ~finishing /\ ~failing /\ exhausted
    /\ CheckObserved => ObservedForOperation
    /\ CheckNotReady => ~ShowsReady

\* failed: deploy.failed, in the step that judges it. Without AtomicFail the judgement
\* is read outside the lock and recorded later, whatever ended the operation meanwhile.
Fail ==
    /\ Deadline /\ FailGuard
    /\ failed' = FailRecord
    /\ IF AtomicFail
          THEN /\ op' = "failed" /\ terminals' = [terminals EXCEPT ![intent] = @ + 1]
               /\ UNCHANGED failing
          ELSE /\ failing' = TRUE /\ UNCHANGED <<op, terminals>>
    /\ UNCHANGED <<intent, finishing, acked, session, up, health, ver, st, req, nreq, expiries, flips, partial,
                   act, state, exhausted, pointer>>

FinishFail ==
    /\ failing
    /\ failing' = FALSE /\ op' = "failed"
    /\ terminals' = [terminals EXCEPT ![intent] = @ + 1]
    /\ UNCHANGED <<intent, finishing, acked, session, up, health, ver, st, req, nreq, expiries, flips, partial,
                   act, state, exhausted, failed, pointer>>

Next ==
    \/ Ack \/ Request \/ Expire \/ Report \/ LoseSession \/ Reconnect
    \/ \E c \in Components : Flip(c)
    \/ Activate \/ FinishActivation \/ MovePointer \/ Cancel \/ NewIntent
    \/ Count \/ Fail \/ FinishFail

SafetySpec == Init /\ [][Next]_vars

\* H1: the cell keeps reporting while it is up; H2: the activator keeps asking while
\* it has no valid request; H3: the validity outlasts the decision (an activation
\* enabled again and again is taken). Cancel is a choice, not a duty: no fairness.
Fairness ==
    /\ WF_vars(Ack) /\ WF_vars(Report) /\ WF_vars(Request) /\ WF_vars(Reconnect)
    /\ SF_vars(Activate) /\ WF_vars(FinishActivation) /\ WF_vars(FinishFail)
LiveSpec == SafetySpec /\ Fairness

----------------------------------------------------------------------------------
\* Safety, at the instant of the decision.
ActivatedOnValidRequest ==
    act.intent # 0 => /\ act.valid /\ act.req.intent = act.intent
                      /\ act.req.session = act.session /\ act.status.session = act.session
ActivatedOnFreshStatus == act.intent # 0 => act.status.base >= act.req.ver
ActivatedWithEveryComponentReady ==
    act.intent # 0 => \A c \in Required(act.intent) : act.status.comps[c] = "ready"
\* A revision with no component is activated only for the removal of the last app.
EmptyActivatedOnlyForRemoval == act.intent \notin EmptyDeploys
\* Once an operation's activation is recorded, the pointer is the one it set: the release,
\* or none for a removal; and a pointer an intent set follows that intent's terminal.
PointerFollowsTheTerminal ==
    /\ (op = "activated" /\ act.intent = intent) => pointer.by = intent
    /\ pointer.by # 0 => pointer.target = Target(pointer.by) /\ terminals[pointer.by] = 1
\* One terminal per operation: activation and cancellation never both win.
OneTerminal == \A i \in 1..MaxIntents : terminals[i] <= 1
\* DEGRADED keeps the activation's record.
DegradedKeepsHistory == state = "degraded" => act.intent # 0
\* A failure is taken only on a budget counted and a cell observing the operation now.
FailedOnObservedDeadline == failed.intent # 0 => failed.observed /\ failed.exhausted
\* A revision its latest status showed Ready was not failed.
FailedOnlyWhileNotReady == failed.intent # 0 => ~failed.ready
\* A failed operation activated nothing for its intent.
FailedActivatesNothing == op = "failed" => act.intent # intent

\* Liveness: a cell that stays up, healthy and reporting gets the operation ended:
\* activated, cancelled, or failed on a deadline that ran out before a status showed
\* every component Ready (no fairness on Fail: only Activate is a duty here).
Settles == <>[](up /\ \A c \in Components : health[c]) => <>(op \in {"activated", "cancelled", "failed"})

TypeOK ==
    /\ intent \in 1..MaxIntents
    /\ op \in {"inflight", "activated", "cancelled", "failed"} /\ finishing \in BOOLEAN
    /\ exhausted \in BOOLEAN /\ failing \in BOOLEAN
    /\ acked \in BOOLEAN /\ up \in BOOLEAN /\ session \in 1..MaxSessions
    /\ health \in [Components -> BOOLEAN]
    /\ ver \in Nat /\ nreq \in 0..MaxRequests /\ expiries \in 0..MaxExpiries
    /\ st.comps \in [Components -> States]
    /\ terminals \in [1..MaxIntents -> Nat]
    /\ state \in {"pending", "active", "degraded"}
    /\ pointer \in [by : 0..MaxIntents, target : {"release", "none"}]
=================================================================================
