----------------------------- MODULE ApplyDesign -----------------------------
\* The simplified apply design of phase 3 (#1071), one environment in one cell,
\* every mechanism on shared state:
\*   - exclusive namespaces per environment, owned through the lifecycle, with
\*     the owner reference on the first write;
\*   - roots with a fresh identity per revision and an irreversible retirement
\*     (Preparing, Retained, Retiring, Gone);
\*   - one permanent KEDA ScaledObject per workload (the HPA it derives is part
\*     of the same chain);
\*   - a canary of two workloads with the operator as the only writer of the
\*     weights; analysis runs are not modelled beyond the verification step;
\*   - the application port behind a stable named port: a port change is an
\*     ordinary workload change, so it has no protocol of its own here;
\*   - cert-manager writing the Secret with its owner reference, to a
\*     destination named by the issuance identity;
\*   - the B9 barrier: every write that can land late (the operator's CREATE and
\*     cert-manager's Secret) is admitted by one conditional update of the
\*     environment's record, and a deletion without evidence stays pending.
\*
\* Actors: two operator leaders (generation 1 and 2), the agent (desired
\* revision, deletion), the API server (admission, storage, timeout, crash),
\* the activation API of the core, two routers, KEDA, cert-manager, the garbage
\* collector, the namespace controller, an administrator (pauses), and the
\* external deleter of the weighted object.
\*
\* Each Guard* constant is one structural guarantee or one guard of the design.
\* TRUE is the design; each configuration with one guard FALSE must violate the
\* invariant that guard protects. Assume* constants are the environment
\* hypotheses of progress (section 11.4 of the design).
EXTENDS Naturals, FiniteSets

CONSTANTS
  NRoots,            \* revisions, each with a fresh root identity
  MaxLosses,         \* losses of the weighted object
  GuardSingleChain, GuardFreshIdentity, GuardExclusiveIssuer,
  GuardSingleWeightWriter, GuardIndependentPause, GuardExclusiveNamespace,
  GuardBarrierCAS, GuardDecisionCAS, GuardDrainInstalled, GuardNo5xxProof,
  GuardRequery, GuardScaleDrain, GuardProtectedCheck, GuardDrainPending,
  AssumeEvidence,    \* evidence eventually ends every admitted request
  Mechanisms         \* subset of {"scale", "traffic", "faults"} the run explores

Roots == 1..NRoots
Routers == {"R1", "R2"}
Leaders == {"L1", "L2"}
Writers == {"op", "cm"}   \* the operator's CREATE, cert-manager's Secret
LeaderGen(l) == IF l = "L1" THEN 1 ELSE 2
\* Revision 3 repeats revision 1's content (A, B, C with C equal to A).
Content(r) == IF r = 3 THEN 1 ELSE r

VARIABLES
  auth,          \* the record: gen, phase, ver (decision version)
  desired,       \* the revision the agent wants
  confirmed,     \* root of the confirmed revision (recovery target)
  candidate,     \* root being promoted, 0 for none
  candRev,       \* revision of the candidate
  confRev,       \* revision of the confirmed root
  plan,          \* per leader: a retirement decided on a read (ver, root)
  staleWrite,    \* a leader of a closed generation changed the decision
  st,            \* per root: none, Preparing, Retained, Retiring, Gone
  retiredEver,   \* per root: it entered Retiring once
  installed,     \* per router: the roots its installed configuration sends to
  inflight,      \* roots with requests in flight from a router
  wUID,          \* the weighted object's identity, 0 when absent
  wNext,         \* identities used for it so far
  published,     \* the step written in the weighted object (0, 1, 2 = 100)
  verified,      \* the last step certified
  cPhase,        \* canary: idle, progress, recovering
  losses,        \* losses of the weighted object so far
  adminPause,    \* the administrator's pause of the progression
  adminIntent,   \* what the administrator last asked for
  act,           \* activation: none, requested, unknown, confirmed, rejected
  apiActive,     \* the root the core's API holds as ACTIVE
  apiRejected,   \* the core's API rejected the candidate
  chains,        \* per root: its scale chains (SO, HPA)
  mode,          \* scale mode of the component: manual, hpa
  replicas,      \* replicas of the workload (0 or 1)
  kedaWrite,     \* a KEDA write of the target decided and not landed
  scalePause,    \* the administrator's scale pause (paused-replicas 0)
  certified,     \* the pause was certified
  req,           \* per writer: st, owner, phaseRead
  pend,          \* writers whose admission is recorded and not resolved
  secret,        \* per destination: the root whose issuance wrote it, 0 none
  nsPhase,       \* application namespace: Active, Terminating, Gone
  foreign,       \* an object of another domain lives in the namespace
  foreignHit,    \* an effect changed or deleted another domain's object
  leaked,        \* a write landed after the namespace or the environment went
  liveDeleted,   \* a child a protected root needs was deleted
  ack            \* the deletion was acknowledged

decisionVars == <<auth, desired, confirmed, candidate, candRev, confRev, plan, staleWrite>>
rootVars == <<st, retiredEver>>
trafficVars == <<installed, inflight>>
canaryVars == <<wUID, wNext, published, verified, cPhase, losses, adminPause, adminIntent>>
activationVars == <<act, apiActive, apiRejected>>
scaleVars == <<chains, mode, replicas, kedaWrite, scalePause, certified>>
barrierVars == <<req, pend>>
worldVars == <<secret, nsPhase, foreign, foreignHit, leaked, liveDeleted, ack>>
vars == <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

Open == auth.phase = "Open"
Protected == ({confirmed, candidate} \ {0})
Dest(r) == IF GuardExclusiveIssuer THEN r ELSE 1
Targets == {confirmed} \cup (IF cPhase # "idle" /\ wUID # 0 /\ published > 0 THEN {candidate} ELSE {})
Free(w) == w \notin pend /\ req[w].st \in {"none", "persisted", "refused", "lost"}
Bump == auth' = [auth EXCEPT !.ver = @ + 1]

Init ==
  /\ auth = [gen |-> 1, phase |-> "Open", ver |-> 0]
  /\ desired = 1 /\ confirmed = 1 /\ candidate = 0 /\ candRev = 0 /\ confRev = 1
  /\ plan = [l \in Leaders |-> [ver |-> 0, root |-> 0]]
  /\ staleWrite = FALSE
  /\ st = [r \in Roots |-> IF r = 1 THEN "Retained" ELSE "none"]
  /\ retiredEver = [r \in Roots |-> FALSE]
  /\ installed = [x \in Routers |-> {1}] /\ inflight = {}
  /\ wUID = 0 /\ wNext = 0 /\ published = 0 /\ verified = 0 /\ cPhase = "idle"
  /\ losses = 0 /\ adminPause = FALSE /\ adminIntent = FALSE
  /\ act = "none" /\ apiActive = 1 /\ apiRejected = FALSE
  /\ chains = [r \in Roots |-> IF r = 1 THEN {"SO"} ELSE {}]
  /\ mode = "manual" /\ replicas = 1 /\ kedaWrite = FALSE
  /\ scalePause = FALSE /\ certified = FALSE
  /\ req = [w \in Writers |-> [st |-> "none", owner |-> 0, phaseRead |-> "Open"]]
  /\ pend = {}
  /\ secret = [d \in Roots |-> IF d = 1 THEN 1 ELSE 0]
  /\ nsPhase = "Active" /\ foreign = ~GuardExclusiveNamespace
  /\ foreignHit = FALSE /\ leaked = FALSE /\ liveDeleted = FALSE /\ ack = FALSE

-----------------------------------------------------------------------------
\* Revisions and roots.

AgentAdvance ==
  /\ Open /\ desired < NRoots
  /\ desired' = desired + 1
  /\ UNCHANGED <<auth, confirmed, candidate, candRev, confRev, plan, staleWrite>>
  /\ UNCHANGED <<rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

\* The leader in force decides the candidate of the desired revision (one
\* conditional update of the record) and sends its CREATE through the barrier.
\* The identity is the revision's own. Without GuardFreshIdentity, a revision
\* whose content an older root already has reuses that root, whatever its state.
ReusedRoot(d) == {r \in Roots : r < d /\ Content(r) = Content(d) /\ st[r] # "none"}

Prepare ==
  /\ Open /\ candidate = 0 /\ desired > confRev /\ act = "none"
  /\ LET id == IF ~GuardFreshIdentity /\ ReusedRoot(desired) # {}
                 THEN CHOOSE r \in ReusedRoot(desired) : TRUE ELSE desired IN
       /\ st[id] = "none" \/ id # desired
       /\ candidate' = id /\ candRev' = desired
       /\ IF st[id] = "none" /\ Free("op")
            THEN req' = [req EXCEPT !["op"] = [st |-> "sent", owner |-> id, phaseRead |-> auth.phase]]
            ELSE IF st[id] = "none" THEN FALSE ELSE UNCHANGED req
  /\ Bump
  /\ UNCHANGED <<desired, confirmed, confRev, plan, staleWrite>>
  /\ UNCHANGED <<rootVars, trafficVars, canaryVars, activationVars, scaleVars, pend, worldVars>>

\* A CREATE of the candidate that ended refused, or lost with its evidence, is
\* sent again under the same identity: the identity was never stored.
ResendCreate ==
  /\ Open /\ candidate # 0 /\ st[candidate] = "none"
  /\ Free("op") /\ req["op"].owner = candidate /\ req["op"].st \in {"refused", "lost"}
  /\ req' = [req EXCEPT !["op"] = [st |-> "sent", owner |-> candidate, phaseRead |-> auth.phase]]
  /\ UNCHANGED <<pend, decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, worldVars>>

RootReady(r) ==
  /\ st[r] = "Preparing"
  /\ st' = [st EXCEPT ![r] = "Retained"]
  /\ UNCHANGED <<decisionVars, retiredEver, trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

\* Retirement, in two steps by a leader: the decision on a read of the record,
\* then its conditional update. A root is retired only when no role protects
\* it and no router still sends to it, nor has a request on its way to it.
Drained(r) ==
  IF GuardDrainInstalled
    THEN (\A x \in Routers : r \notin installed[x]) /\ r \notin inflight
    ELSE r \notin Targets

PlanRetire(l, r) ==
  /\ LeaderGen(l) = auth.gen /\ Open /\ plan[l].root = 0
  /\ st[r] = "Retained"
  /\ GuardProtectedCheck => r \notin Protected
  /\ Drained(r)
  /\ plan' = [plan EXCEPT ![l] = [ver |-> auth.ver, root |-> r]]
  /\ UNCHANGED <<auth, desired, confirmed, candidate, candRev, confRev, staleWrite>>
  /\ UNCHANGED <<rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

CommitRetire(l) ==
  /\ plan[l].root # 0
  /\ LET r == plan[l].root IN
       IF ~GuardDecisionCAS \/ (plan[l].ver = auth.ver /\ LeaderGen(l) = auth.gen)
         THEN /\ st' = [st EXCEPT ![r] = "Retiring"]
              /\ retiredEver' = [retiredEver EXCEPT ![r] = TRUE]
              /\ Bump
              /\ staleWrite' = (staleWrite \/ LeaderGen(l) < auth.gen)
         ELSE UNCHANGED <<st, retiredEver, auth, staleWrite>>
  /\ plan' = [plan EXCEPT ![l] = [ver |-> 0, root |-> 0]]
  /\ UNCHANGED <<desired, confirmed, candidate, candRev, confRev>>
  /\ UNCHANGED <<trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

\* The leader of generation 2 takes over; the old one may still hold a plan.
Takeover ==
  /\ auth.gen = 1 /\ Open
  /\ auth' = [auth EXCEPT !.gen = 2, !.ver = @ + 1]
  /\ UNCHANGED <<desired, confirmed, candidate, candRev, confRev, plan, staleWrite>>
  /\ UNCHANGED <<rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

\* DELETE of the root (UID and resourceVersion, foreground): the garbage
\* collector removes its children, the scale chain among them.
DeleteRoot(r) ==
  /\ st[r] = "Retiring"
  /\ st' = [st EXCEPT ![r] = "Gone"]
  /\ chains' = [chains EXCEPT ![r] = {}]
  /\ UNCHANGED <<decisionVars, retiredEver, trafficVars, canaryVars, activationVars>>
  /\ UNCHANGED <<mode, replicas, kedaWrite, scalePause, certified, barrierVars, worldVars>>

-----------------------------------------------------------------------------
\* Traffic: two routers install the configuration with a delay each.

Propagate(x) ==
  /\ "traffic" \in Mechanisms
  /\ installed[x] # Targets
  /\ installed' = [installed EXCEPT ![x] = Targets]
  /\ UNCHANGED <<decisionVars, rootVars, inflight, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

Forward(x, r) ==
  /\ "traffic" \in Mechanisms
  /\ r \in installed[x] /\ r \notin inflight /\ nsPhase = "Active"
  /\ inflight' = inflight \cup {r}
  /\ UNCHANGED <<decisionVars, rootVars, installed, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

Answer(r) ==
  /\ r \in inflight
  /\ inflight' = inflight \ {r}
  /\ UNCHANGED <<decisionVars, rootVars, installed, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

-----------------------------------------------------------------------------
\* Canary: the operator is the only writer of the weights.

StartCanary ==
  /\ Open /\ candidate # 0 /\ st[candidate] = "Retained" /\ cPhase = "idle" /\ act = "none"
  /\ wNext < MaxLosses + NRoots
  /\ wUID' = wNext + 1 /\ wNext' = wNext + 1
  /\ published' = 0 /\ verified' = 0 /\ cPhase' = "progress"
  /\ UNCHANGED <<losses, adminPause, adminIntent>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

Publish ==
  /\ Open /\ cPhase = "progress" /\ wUID # 0 /\ ~adminPause
  /\ published = verified /\ verified < 2
  /\ published' = published + 1
  /\ UNCHANGED <<wUID, wNext, verified, cPhase, losses, adminPause, adminIntent>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

\* Endpoints, traffic and analysis of the published step certify it.
Verify ==
  /\ cPhase = "progress" /\ wUID # 0 /\ published = verified + 1
  /\ verified' = published
  /\ UNCHANGED <<wUID, wNext, published, cPhase, losses, adminPause, adminIntent>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

\* The external deleter removes the weighted object, and with it the weights:
\* the stable route alone serves. A loss during a recovery starts another.
Lose ==
  /\ "faults" \in Mechanisms
  /\ wUID # 0 /\ losses < MaxLosses
  /\ wUID' = 0 /\ published' = 0 /\ cPhase' = "recovering" /\ losses' = losses + 1
  /\ UNCHANGED <<wNext, verified, adminPause, adminIntent>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

\* Recovery: recreate at 100/0 (stable only), publish the verified step,
\* resume on the exact distribution.
Recreate ==
  /\ cPhase = "recovering" /\ wUID = 0 /\ wNext < MaxLosses + NRoots
  /\ wUID' = wNext + 1 /\ wNext' = wNext + 1 /\ published' = 0
  /\ UNCHANGED <<verified, cPhase, losses, adminPause, adminIntent>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

Republish ==
  /\ cPhase = "recovering" /\ wUID # 0 /\ published # verified
  /\ published' = verified
  /\ UNCHANGED <<wUID, wNext, verified, cPhase, losses, adminPause, adminIntent>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

Resume ==
  /\ cPhase = "recovering" /\ wUID # 0 /\ published = verified
  /\ cPhase' = "progress"
  /\ adminPause' = IF GuardIndependentPause THEN adminPause ELSE FALSE
  /\ UNCHANGED <<wUID, wNext, published, verified, losses, adminIntent>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

\* Without GuardSingleWeightWriter another controller (the Rollouts adapter)
\* also writes the weights.
SecondWeightWriter ==
  /\ ~GuardSingleWeightWriter
  /\ wUID # 0 /\ published < 2
  /\ published' = published + 1
  /\ UNCHANGED <<wUID, wNext, verified, cPhase, losses, adminPause, adminIntent>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

AdminPause ==
  /\ "faults" \in Mechanisms
  /\ adminPause' = ~adminPause /\ adminIntent' = ~adminPause
  /\ UNCHANGED <<wUID, wNext, published, verified, cPhase, losses>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, activationVars, scaleVars, barrierVars, worldVars>>

-----------------------------------------------------------------------------
\* Activation through the core's API, with a lost answer and compensation.

RequestActivation ==
  /\ Open /\ cPhase = "progress" /\ verified = 2 /\ act = "none"
  /\ act' = "requested"
  /\ UNCHANGED <<apiActive, apiRejected>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, scaleVars, barrierVars, worldVars>>

ApiConfirm ==
  /\ act = "requested"
  /\ apiActive' = candidate
  /\ act' \in {"confirmed", "unknown"}
  /\ UNCHANGED apiRejected
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, scaleVars, barrierVars, worldVars>>

ApiReject ==
  /\ act = "requested"
  /\ apiRejected' = TRUE
  /\ act' \in {"rejected", "unknown"}
  /\ UNCHANGED apiActive
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, scaleVars, barrierVars, worldVars>>

\* A lost answer is resolved by asking the API again.
Requery ==
  /\ GuardRequery /\ act = "unknown"
  /\ act' = IF apiActive = candidate THEN "confirmed" ELSE "rejected"
  /\ UNCHANGED <<apiActive, apiRejected>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, scaleVars, barrierVars, worldVars>>

CommitActivation ==
  /\ act = "confirmed" /\ Open
  /\ confirmed' = candidate /\ confRev' = candRev /\ candidate' = 0 /\ candRev' = 0
  /\ Bump
  /\ act' = "none"
  /\ wUID' = 0 /\ cPhase' = "idle" /\ published' = 0 /\ verified' = 0
  /\ UNCHANGED <<desired, plan, staleWrite, apiActive, apiRejected>>
  /\ UNCHANGED <<wNext, losses, adminPause, adminIntent>>
  /\ UNCHANGED <<rootVars, trafficVars, scaleVars, barrierVars, worldVars>>

\* Compensation keeps the confirmed root and drops the candidate; the revision
\* is not prepared again under the same identity. Without
\* GuardRequery a lost answer is taken as a failure.
Compensate ==
  /\ Open
  /\ act = "rejected" \/ (~GuardRequery /\ act = "unknown")
  /\ candidate' = 0 /\ candRev' = 0 /\ Bump
  /\ act' = "none" /\ apiRejected' = FALSE
  /\ wUID' = 0 /\ cPhase' = "idle" /\ published' = 0 /\ verified' = 0
  /\ UNCHANGED <<desired, confirmed, confRev, plan, staleWrite, apiActive>>
  /\ UNCHANGED <<wNext, losses, adminPause, adminIntent>>
  /\ UNCHANGED <<rootVars, trafficVars, scaleVars, barrierVars, worldVars>>

-----------------------------------------------------------------------------
\* Scale: one ScaledObject per workload; KEDA and the HPA it derives write
\* /scale as one chain.

SetMode ==
  /\ "scale" \in Mechanisms
  /\ Open
  /\ mode' = IF mode = "manual" THEN "hpa" ELSE "manual"
  /\ chains' = IF ~GuardSingleChain /\ mode = "manual"
                 THEN [r \in Roots |-> IF st[r] \in {"Preparing", "Retained"} THEN chains[r] \cup {"HPA"} ELSE chains[r]]
                 ELSE chains
  /\ UNCHANGED <<replicas, kedaWrite, scalePause, certified>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, barrierVars, worldVars>>

KedaDecide ==
  /\ "scale" \in Mechanisms
  /\ ~scalePause /\ ~kedaWrite /\ replicas = 0
  /\ kedaWrite' = TRUE
  /\ UNCHANGED <<chains, mode, replicas, scalePause, certified>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, barrierVars, worldVars>>

KedaLand ==
  /\ "scale" \in Mechanisms
  /\ kedaWrite
  /\ replicas' = 1 /\ kedaWrite' = FALSE
  /\ UNCHANGED <<chains, mode, scalePause, certified>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, barrierVars, worldVars>>

KedaScaleDown ==
  /\ "scale" \in Mechanisms
  /\ replicas = 1 /\ ~kedaWrite
  /\ replicas' = 0
  /\ UNCHANGED <<chains, mode, kedaWrite, scalePause, certified>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, barrierVars, worldVars>>

ScalePause ==
  /\ "scale" \in Mechanisms
  /\ ~scalePause
  /\ scalePause' = TRUE
  /\ UNCHANGED <<chains, mode, replicas, kedaWrite, certified>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, barrierVars, worldVars>>

\* The pause is certified at zero replicas once no write of the chain decided
\* before it is still on its way (KEDA's observed generation).
CertifyPause ==
  /\ "scale" \in Mechanisms
  /\ scalePause /\ ~certified /\ replicas = 0
  /\ GuardScaleDrain => ~kedaWrite
  /\ certified' = TRUE
  /\ UNCHANGED <<chains, mode, replicas, kedaWrite, scalePause>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, barrierVars, worldVars>>

ScaleResume ==
  /\ "scale" \in Mechanisms
  /\ scalePause
  /\ scalePause' = FALSE /\ certified' = FALSE
  /\ UNCHANGED <<chains, mode, replicas, kedaWrite>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, barrierVars, worldVars>>

-----------------------------------------------------------------------------
\* cert-manager issues the Secret of a root's Certificate, with the owner
\* reference, through the barrier.

Issue(r) ==
  /\ st[r] \in {"Preparing", "Retained"} /\ secret[Dest(r)] # r /\ Free("cm")
  /\ req' = [req EXCEPT !["cm"] = [st |-> "sent", owner |-> r, phaseRead |-> auth.phase]]
  /\ UNCHANGED <<pend, decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, worldVars>>

\* The garbage collector deletes a Secret whose owner is gone.
CollectSecret(d) ==
  /\ secret[d] # 0 /\ st[secret[d]] = "Gone"
  /\ secret' = [secret EXCEPT ![d] = 0]
  /\ liveDeleted' = (liveDeleted \/ \E r \in Protected : Dest(r) = d)
  /\ UNCHANGED <<nsPhase, foreign, foreignHit, leaked, ack>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars>>

-----------------------------------------------------------------------------
\* The B9 barrier and the API server.

\* The webhook admits a write by one conditional update that checks the
\* environment is open and records the write as pending. Without
\* GuardBarrierCAS it decides on the phase the writer read before sending.
Admissible(w) == IF GuardBarrierCAS THEN Open ELSE req[w].phaseRead = "Open"

Admit(w) ==
  /\ req[w].st = "sent" /\ Admissible(w)
  /\ req' = [req EXCEPT ![w].st = "admitted"]
  /\ pend' = pend \cup {w}
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, worldVars>>

Deny(w) ==
  /\ req[w].st = "sent" /\ ~Admissible(w)
  /\ req' = [req EXCEPT ![w].st = "refused"]
  /\ UNCHANGED <<pend, decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, worldVars>>

\* Storage: the object lands, whatever the namespace's state by then.
Persist(w) ==
  /\ req[w].st \in {"admitted", "executing"}
  /\ req' = [req EXCEPT ![w].st = "persisted"]
  /\ LET r == req[w].owner IN
       /\ leaked' = (leaked \/ nsPhase = "Gone" \/ auth.phase = "Deleted")
       /\ IF w = "op"
            THEN /\ st' = [st EXCEPT ![r] = IF @ = "none" THEN "Preparing" ELSE @]
                 /\ chains' = [chains EXCEPT ![r] = IF st[r] = "none" THEN {"SO"} ELSE @]
                 /\ UNCHANGED <<secret, foreignHit, liveDeleted>>
            ELSE /\ secret' = [secret EXCEPT ![Dest(r)] = r]
                 /\ foreignHit' = (foreignHit \/ (secret[Dest(r)] \notin {0, r} /\ st[secret[Dest(r)]] \in {"Preparing", "Retained"}))
                 /\ UNCHANGED <<st, chains, liveDeleted>>
  /\ UNCHANGED <<pend, decisionVars, retiredEver, trafficVars, canaryVars, activationVars>>
  /\ UNCHANGED <<mode, replicas, kedaWrite, scalePause, certified, nsPhase, foreign, ack>>

Refuse(w) ==
  /\ req[w].st = "admitted"
  /\ req' = [req EXCEPT ![w].st = "refused"]
  /\ UNCHANGED <<pend, decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, worldVars>>

\* The API server answers 5xx while the handler goes on running.
Timeout(w) ==
  /\ req[w].st = "admitted"
  /\ req' = [req EXCEPT ![w].st = "executing"]
  /\ UNCHANGED <<pend, decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, worldVars>>

\* The API server dies before storage; no evidence says so.
Crash(w) ==
  /\ req[w].st \in {"admitted", "executing"}
  /\ req' = [req EXCEPT ![w].st = "lost"]
  /\ UNCHANGED <<pend, decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, worldVars>>

\* A pending write ends on evidence: the recorded UID read back, or a refusal
\* that rules out storage. A 5xx is not such evidence (GuardNo5xxProof). A lost
\* request ends only if evidence eventually comes (AssumeEvidence).
Resolve(w) ==
  /\ w \in pend
  /\ \/ req[w].st \in {"persisted", "refused"}
     \/ ~GuardNo5xxProof /\ req[w].st = "executing"
     \/ AssumeEvidence /\ req[w].st = "lost"
  /\ pend' = pend \ {w}
  /\ UNCHANGED <<req, decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, worldVars>>

-----------------------------------------------------------------------------
\* Deletion of the environment: Open, Closing, Drained, NamespaceDeleting,
\* Deleted, then the acknowledgement.

Close ==
  /\ Open
  /\ auth' = [auth EXCEPT !.phase = "Closing", !.ver = @ + 1]
  /\ UNCHANGED <<desired, confirmed, candidate, candRev, confRev, plan, staleWrite>>
  /\ UNCHANGED <<rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

Drain ==
  /\ auth.phase = "Closing"
  /\ GuardDrainPending => pend = {}
  /\ auth' = [auth EXCEPT !.phase = "Drained"]
  /\ UNCHANGED <<desired, confirmed, candidate, candRev, confRev, plan, staleWrite>>
  /\ UNCHANGED <<rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

DeleteNamespace ==
  /\ auth.phase = "Drained"
  /\ auth' = [auth EXCEPT !.phase = "NamespaceDeleting"]
  /\ nsPhase' = "Terminating"
  /\ UNCHANGED <<desired, confirmed, candidate, candRev, confRev, plan, staleWrite>>
  /\ UNCHANGED <<rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars>>
  /\ UNCHANGED <<secret, foreign, foreignHit, leaked, liveDeleted, ack>>

\* The namespace controller deletes everything it lists, then finalizes.
NamespaceController ==
  /\ nsPhase = "Terminating"
  /\ st' = [r \in Roots |-> IF st[r] = "none" THEN "none" ELSE "Gone"]
  /\ chains' = [r \in Roots |-> {}]
  /\ secret' = [d \in Roots |-> 0]
  /\ foreignHit' = (foreignHit \/ foreign)
  /\ foreign' = FALSE
  /\ inflight' = {}
  /\ nsPhase' = "Gone"
  /\ UNCHANGED <<decisionVars, retiredEver, installed, canaryVars, activationVars>>
  /\ UNCHANGED <<mode, replicas, kedaWrite, scalePause, certified, barrierVars, leaked, liveDeleted, ack>>

VerifyAbsence ==
  /\ auth.phase = "NamespaceDeleting" /\ nsPhase = "Gone"
  /\ auth' = [auth EXCEPT !.phase = "Deleted"]
  /\ UNCHANGED <<desired, confirmed, candidate, candRev, confRev, plan, staleWrite>>
  /\ UNCHANGED <<rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars, worldVars>>

Acknowledge ==
  /\ auth.phase = "Deleted" /\ ~ack
  /\ ack' = TRUE
  /\ UNCHANGED <<secret, nsPhase, foreign, foreignHit, leaked, liveDeleted>>
  /\ UNCHANGED <<decisionVars, rootVars, trafficVars, canaryVars, activationVars, scaleVars, barrierVars>>

-----------------------------------------------------------------------------

Next ==
  \/ AgentAdvance \/ Prepare \/ ResendCreate \/ Takeover
  \/ \E r \in Roots : RootReady(r) \/ DeleteRoot(r) \/ Issue(r) \/ Answer(r)
  \/ \E l \in Leaders : CommitRetire(l) \/ \E r \in Roots : PlanRetire(l, r)
  \/ \E x \in Routers : Propagate(x) \/ \E r \in Roots : Forward(x, r)
  \/ StartCanary \/ Publish \/ Verify \/ Lose \/ Recreate \/ Republish \/ Resume
  \/ SecondWeightWriter \/ AdminPause
  \/ RequestActivation \/ ApiConfirm \/ ApiReject \/ Requery \/ CommitActivation \/ Compensate
  \/ SetMode \/ KedaDecide \/ KedaLand \/ KedaScaleDown \/ ScalePause \/ CertifyPause \/ ScaleResume
  \/ \E d \in Roots : CollectSecret(d)
  \/ \E w \in Writers : Admit(w) \/ Deny(w) \/ Persist(w) \/ Refuse(w) \/ Timeout(w) \/ Crash(w) \/ Resolve(w)
  \/ Close \/ Drain \/ DeleteNamespace \/ NamespaceController \/ VerifyAbsence \/ Acknowledge

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Safety (section 11.2 of the design).

NoForeignMutation == ~foreignHit
NoResurrection == ~leaked
\* Deleted only with the namespace gone and no write that could still land;
\* a write without evidence keeps the deletion pending.
NoFalseDeletion ==
  auth.phase = "Deleted" =>
    /\ nsPhase = "Gone" /\ pend = {}
    /\ \A w \in Writers : req[w].st \notin {"admitted", "executing"}
RetirementIsMonotonic == \A r \in Roots : retiredEver[r] => (st[r] \in {"Retiring", "Gone"} /\ r \notin Protected)
NoLiveChildDeleted ==
  /\ ~liveDeleted
  /\ Open => \A r \in Protected : st[r] \in {"none", "Preparing", "Retained"}
NoStaleMutation == ~staleWrite
SingleScaleChain == \A r \in Roots : Cardinality(chains[r]) <= 1
ScaleTransitionSafe == certified => replicas = 0
StablePathAvailable == Open => \A x \in Routers : \A r \in installed[x] : st[r] = "Retained"
NoTrafficCut == Open => \A r \in inflight : st[r] = "Retained"
ExactSafeStepRecovery ==
  /\ cPhase = "recovering" => published <= verified
  /\ published <= verified + 1
IndependentPause == adminPause = adminIntent
CompensationRestoresContent == Open => st[confirmed] = "Retained"
ActivationMatchesDesired == Open => (apiActive \in {confirmed, candidate} /\ st[apiActive] = "Retained")

-----------------------------------------------------------------------------
\* Progress (section 11.4). The environment hypotheses are weak fairness on
\* the API server (admission and storage), the garbage collector, the
\* namespace controller, the routers, and the operator's own steps; evidence
\* for a lost request comes only under AssumeEvidence.

Fairness ==
  /\ \A w \in Writers : WF_vars(Admit(w) \/ Deny(w)) /\ WF_vars(Persist(w) \/ Refuse(w)) /\ WF_vars(Resolve(w))
  /\ WF_vars(Drain) /\ WF_vars(DeleteNamespace) /\ WF_vars(NamespaceController) /\ WF_vars(VerifyAbsence)
  /\ WF_vars(Acknowledge)

FairSpec == Spec /\ Fairness

DeletionCompletes == auth.phase = "Closing" ~> ack

\* Promotion and retirement additionally assume the operator, the core's API,
\* KEDA's derived controllers and the routers keep taking their steps, and that
\* the API server is eventually healthy: a write admitted again and again is
\* eventually stored (strong fairness), instead of refused or lost forever.
\* The administrator's pause and a deletion are allowed to stop a promotion.
PromotionFairness ==
  /\ Fairness
  /\ \A w \in Writers : SF_vars(Persist(w))
  /\ WF_vars(ResendCreate) /\ WF_vars(StartCanary) /\ WF_vars(Publish) /\ WF_vars(Verify)
  /\ WF_vars(Recreate) /\ WF_vars(Republish) /\ WF_vars(Resume)
  /\ WF_vars(RequestActivation) /\ WF_vars(ApiConfirm \/ ApiReject) /\ WF_vars(Requery)
  /\ WF_vars(CommitActivation) /\ WF_vars(Compensate)
  /\ \A r \in Roots : WF_vars(RootReady(r)) /\ WF_vars(DeleteRoot(r))
  /\ \A x \in Routers : WF_vars(Propagate(x))
  /\ \A r \in Roots : WF_vars(Answer(r))
  /\ WF_vars(Prepare)
  /\ \A l \in Leaders : WF_vars(\E r \in Roots : PlanRetire(l, r)) /\ WF_vars(CommitRetire(l))

PromotionSpec == Spec /\ PromotionFairness

\* A candidate is promoted or compensated, unless the administrator holds the
\* progression or the environment is being deleted.
CandidateResolves == candidate # 0 ~> (candidate = 0 \/ adminPause \/ ~Open)
RetirementCompletes == \A r \in Roots : st[r] = "Retiring" ~> st[r] = "Gone"
\* Once the administrator stops toggling the pause, the candidate settles for
\* good. An administrator who toggles it forever holds the progression
\* forever, in any design, so that is a hypothesis and not a property.
AdminSettles == <>[][~AdminPause]_vars
Converges == AdminSettles => <>[](candidate = 0 \/ adminPause \/ ~Open)
\* A root that no role protects is eventually retired.
RetirementHappens ==
  \A r \in Roots : (Open /\ st[r] = "Retained" /\ r \notin Protected)
                     ~> (st[r] # "Retained" \/ r \in Protected \/ ~Open)

\* Without evidence for a lost request, the deletion stays pending and is never
\* acknowledged (checked with AssumeEvidence FALSE).
LostStaysPending ==
  \A w \in Writers : [](w \in pend /\ req[w].st = "lost" => [](w \in pend /\ ~ack))

-----------------------------------------------------------------------------
\* Reachability of the ten interleavings of section 11.3. Each witness is an
\* action property that must be violated: the counterexample is the trace of
\* the interleaving.

\* 1. CREATE admitted, closing started, storage after it.
W1 == Persist("op") /\ auth.phase = "Closing"
\* 2. 5xx answered, the handler stores later.
W2 == \E w \in Writers : Persist(w) /\ req[w].st = "executing"
\* 3. Issuance lands for a root already retiring or gone (the GC collects it
\* through the owner reference).
W3 == Persist("cm") /\ st[req["cm"].owner] \in {"Retiring", "Gone"}
\* 4. Protection changed between the read and the conditional update.
W4 == \E l \in Leaders : CommitRetire(l) /\ LeaderGen(l) = auth.gen /\ plan[l].ver # auth.ver
\* 5. The old leader writes its decision after the takeover.
W5 == \E l \in Leaders : CommitRetire(l) /\ LeaderGen(l) < auth.gen
\* 6. A KEDA write decided before the pause lands after it.
W6 == KedaLand /\ scalePause
\* 7. The weighted object lost again during a recovery.
W7 == Lose /\ cPhase = "recovering"
\* 8. Routers with different configurations forward to a root being drained.
W8 == \E x \in Routers, r \in Roots : Forward(x, r) /\ installed["R1"] # installed["R2"] /\ r \notin Targets
\* 9. The activation answer is lost and the requery finds a rejection.
W9 == Requery /\ apiActive # candidate
\* 10. Revision C, equal in content to A, prepared after A retired.
W10 == Prepare /\ desired = 3 /\ st[1] \in {"Retiring", "Gone"}

NeverW1 == [][~W1]_vars
NeverW2 == [][~W2]_vars
NeverW3 == [][~W3]_vars
NeverW4 == [][~W4]_vars
NeverW5 == [][~W5]_vars
NeverW6 == [][~W6]_vars
NeverW7 == [][~W7]_vars
NeverW8 == [][~W8]_vars
NeverW9 == [][~W9]_vars
NeverW10 == [][~W10]_vars
=============================================================================
