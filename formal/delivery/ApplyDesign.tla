----------------------------- MODULE ApplyDesign -----------------------------
\* The simplified apply design of phase 3 (#1071) on one shared state.
\*
\* Actors: the core API (intent, certification requests, activation), the
\* agent (delivery of the intent to the cell), two operator leaders, the
\* webhook of the write barrier, the API server (storage, refusal, 5xx while
\* the handler runs, crash), the namespace controller, the garbage collector,
\* cert-manager, KEDA and the HPA it derives, the analysis controller, two
\* routers, the external deleter of the weighted object, the administrator
\* (pause) and the environment (worker health).
\*
\* One module, one state. Each configuration enables the mechanisms of one
\* scenario (constant Mechanisms) so that every interaction the design must
\* survive is explored with the mechanisms it involves, at a size TLC
\* finishes. Each Guard constant is one guarantee of the design: TRUE is the
\* design, and a configuration with one guard FALSE must violate the property
\* that guard protects.
EXTENDS Integers, FiniteSets

CONSTANTS
  NRev,          \* revisions A, B, C (1..3); C repeats A's server content
  NSteps,        \* canary steps after 100/0: 1 means 0/100, 3 means 20, 50, 100
  MaxLosses,     \* losses of the weighted object
  MaxOpFailures, \* refusals and crashes of the requests of a handoff
  NAttempts,     \* slots of the write barrier
  ScaleBudget,   \* writes of /scale and configuration changes per server root
  Mechanisms,    \* subset of the mechanism names below
  Feasible,      \* the candidate's worker can become healthy
  AssumeEvidence,\* a crashed request eventually has terminal evidence (audit)
  Witness,       \* 0, or the interleaving of section 11.3 whose monitor runs
  GActivationIntent, GCertCurrent, GBarrierCAS, GEvidenceSameAttempt,
  GReadAfterStore, GUpdateProof, GResolveCAS, GDrainPending, GNo5xxProof,
  GVerifyAbsence, GExclusiveNamespace, GExclusiveIssuer, GNoIssuanceInFlight,
  GSingleChain, GChainTarget, GCanonicalChain, GScaleOrder,
  GPauseDrain, GResumeExact, GAnalysisCurrent,
  GPublishBeforeAdvance, GInvalidateOnLoss,
  GSingleWeightWriter, GIndependentPause, GQueuePause, GStableRoute,
  GBackendReady, GDrainInflight, GDrainInstalled, GAdmitLiveOwner, GFreshIdentity,
  GAnalysisBarrier, GRecoverInitial, GResultBound, GCreatePaused, GScaleObserved,
  GProtectedCheck, GDecisionVersion,
  GContentProtect, \* the operator protects what each protected revision's content refers to, not what a root referred to when it was created
  GRewriteFirst,   \* no root is retired before the confirmed revision rewrote the roots it reuses
  GStaleRouteFirst, \* "reroute": the replaced IngressRoute goes right after the pass that wrote the new one, before the instance it leads to
  GConfirmedRewrite, \* the cell writes the confirmed revision's reused roots again even while the spec names another revision
  GPreserveBoth, GRequery, GRestoreWorker, GRestore,
  GRequeryOutcome, \* the cell learns its candidate's end from the operation's terminal, not from ACTIVE
  GAbandonAfterRestore, \* the candidate is dropped only once the confirmed content is back
  GCertifyDeferred,     \* the certification refuses a candidate whose deferred objects another owner holds
  GReportHeld,          \* the release's status says why such a candidate is not Ready (DeferredWriteRefused)
  GConfirmRefused,      \* the cell's confirmation write is refused while such an object is held (ErrConfirmRefused)
  GRecheckDeferred,     \* each certification runs the dry run again, a recertification of a revision too
  GConfirmDeferred, \* the confirmation writes the candidate's values on a worker root it reuses
  GStableAfterActive, \* the stable route and the worker move to a revision once the record confirms it
  GCanaryOnlyWeights, \* only a canary weighs traffic to a candidate the core has not activated
  GScaleAdmit,   \* the admission refuses an autoscaler's /scale write off the paused count
  GAttemptRV,    \* environment: the API server stores a write only on the resourceVersion
  GDeleteAdmit,  \* the admission refuses the deletion of a paused Deployment by name
  GDeleteCollection, \* ... and by collection, whose request names no object
  GLastFinalizer, \* ... and the update that removes its last finalizer
  GScaleBounds,  \* the admission checks the ScaledObject's minimum, not only the pause
  GNoWriterExemption, \* the admission applies the bounds to the operator's writes too
                 \* its attempt carries (FALSE is a mutant of the environment, not of ours)
  GRenameBack,   \* the operator hands the fields of a patch back to its stable manager
  GRecoverHeld,  \* a new generation hands back the fields an older one left held
  GRouteAfterTable, \* HTTP at zero: the route moves to the interceptor only once it routes the host
  GMinAfterRoute,   \* ... the minimum drops to zero only once the route is on the interceptor
  GDropAfterRoute,  \* ... the InterceptorRoute goes only once the route is back on the Service
  GNoHttpScaledObject, \* ... the admission refuses every HTTPScaledObject, so the add-on creates no ScaledObject of its own
  GWakeFirst,       \* ... the route leaves the interceptor only after the minimum is back to 1
  GFenceFresh,      \* ... a Doze or a mode change voids the fence the route was waiting on
  GStatusFenced,    \* "status": the barrier holds the operator's status write pending like any attempt
  GAdmissionAnswer, \* the operator's own attempt ends on the API server's answer that the admission
                    \* chain refused it after the barrier recorded it (#1246): a later webhook failed, or
                    \* the barrier's own answer was lost. That answer is a 500 whose one cause is the
                    \* dispatcher's "failed calling webhook", returned before storage runs
  GAdmissionShape,  \* ... and only that shape counts: a 5xx known by its code alone, such as the 504
                    \* the API server answers while the handler still runs, is no such answer
  GTombstone        \* ... and that answer, for an attempt not on record yet, leaves a tombstone the
                    \* barrier's late record write of the attempt is refused on; a new generation
                    \* collects the tombstones

On(m) == m \in Mechanisms
\* "revisions"  the agent delivers B and C
\* "leaders"    a second leader takes over
\* "b9"         creations go through the write barrier
\* "update"     the operator patches an existing object through the barrier
\* "issuance"   cert-manager writes the Secret through the barrier
\* "deletion"   the environment is deleted
\* "promote"    a prepared candidate is promoted
\* "canary"     the server is promoted by steps; otherwise its stable route
\*              moves to the candidate in one write
\* "loss"       the weighted object can be lost
\* "analysis"   each step is analysed by an AnalysisRun
\* "traffic"    requests are forwarded and answered
\* "routers"    the two routers install configurations independently
\* "reroute"    the stable route moves through a new routes root: the IngressRoute of
\*              the root it replaces stays, with the same host and priority, and a
\*              router that holds both serves the old one (observed on Traefik, #1719)
\* "scale"      KEDA, the HPA and mode changes act on the servers
\* "pause"      the administrator pauses and resumes
\* "worker"     the candidate's worker can fail
\* "deadline"   the core ends an operation in flight without activating it (its
\*              progress deadline, or a cancellation)
\* "held"       another owner holds an object the candidate writes on the worker root
\*              it shares with the confirmed revision, from before the certification,
\*              and lets it go at some point or never
\* "heldlate"   with "held": another owner can also take it while the candidate is in
\*              flight, after its certification too
\* "handoff"    a patch takes three requests through the barrier: a rename of
\*              the operator's entry in managedFields to the attempt's, the
\*              apply under the attempt's manager, and a rename back; each is a
\*              barrier attempt of its own, conditional on the resourceVersion.
\*              FieldOwnership.tla checks which manager holds which field; here
\*              fl.held records an entry an attempt holds, by the generation
\*              that renamed it.
\* "status"     the operator's certification is its write of the release's
\*              status (Ready with the evidence), a barrier attempt of its own
\*              that can be stored late; otherwise Certify is one atomic step.

Revs == 1..NRev
Comps == {"srv", "wrk"}
\* Content of each revision per component: A = (1, 1), B = (2, 2), C = (1, 2).
Content(r, c) == IF r = 1 THEN 1 ELSE IF r = 2 THEN 2 ELSE IF c = "srv" THEN 1 ELSE 2
Units == Revs \X Comps          \* <<r, c>>: the root first created for revision r
NoUnit == <<0, "none">>
UnitsOrNone == Units \cup {NoUnit}
Leaders == {"L1", "L2"}
LeaderGen(l) == IF l = "L1" THEN 1 ELSE 2
Routers == {"R1", "R2"}
Attempts == 1..NAttempts
Steps == 0..NSteps               \* index of the canary step; NSteps is 100%
UnitStates == {"none", "Preparing", "Retained", "Retiring", "Terminating", "Gone"}
Live(s) == s \in {"Preparing", "Retained", "Retiring", "Terminating"}
\* Resources written through the barrier.
ResKinds == {"unit", "update", "weighted", "secret", "analysis", "rename", "back", "status"}
\* The conditional updates of an existing object: the patch and, with the
\* handoff, the two renames of its managedFields.
UpdateKinds == {"update", "rename", "back"}

VARIABLES
  auth,      \* the administrative record: gen, applied (generation allowed to write), ver, phase
  core,      \* core API: desired, delivered, req (certification request), cert, active, answer, terminal, deleting,
             \* held (the release's status reports the candidate's deferred write refused)
  dec,       \* cell decision: confirmed, candidate, phase, known (answer the cell knows)
  plan,      \* per leader: a retirement decided on a read of the record
  st,        \* per unit: lifecycle state
  retired,   \* units that ever entered Retiring
  snap,      \* per revision: the unit of each component
  urv,       \* per unit: resourceVersion of its root object
  lw,        \* per unit: the revision whose content its objects were last written under
  cn,        \* canary of the server component
  rt,        \* per router: installed configuration
  inflight,  \* requests in flight: <<router, unit, path>>, path "svc" or "icpt" (through the interceptor)
  sc,        \* per unit: scale chain and replicas
  pz,        \* pause: req (queued), eff (effective), cert (certified at zero)
  att,       \* barrier: per attempt slot
  pend,      \* barrier: pending admissions in the record
  rsv,       \* barrier: a resolution read and not yet written
  secret,    \* per destination: owner unit of the Secret, NoUnit when absent
  ns,        \* namespaces: app, exec, listed, verified
  wk,        \* worker: running unit, unhealthy units
  fl,        \* observation flags and the deletion tomb, ack, reserve
  mon        \* sequence monitor of the witness under check

coreVars == <<core>>
decVars == <<dec, plan>>
unitVars == <<st, retired, snap, urv, lw>>
trafVars == <<rt, inflight>>
scaleVars == <<sc, pz>>
barVars == <<att, pend, rsv>>
worldVars == <<secret, ns, wk, fl>>
vars == <<auth, core, dec, plan, st, retired, snap, urv, lw, cn, rt, inflight, sc, pz,
          att, pend, rsv, secret, ns, wk, fl, mon>>

-----------------------------------------------------------------------------
\* Derived views.

Open == auth.phase = "Open"
Writer == auth.applied = auth.gen        \* the current leader may write
SrvOf(r) == IF r = 0 THEN NoUnit ELSE snap[r]["srv"]
WrkOf(r) == IF r = 0 THEN NoUnit ELSE snap[r]["wrk"]
SnapUnits(r) == IF r = 0 THEN {} ELSE {snap[r][c] : c \in Comps} \ {NoUnit}
\* A worker root's objects reference the server of the revision whose content they were last
\* written under: a revision that reuses the root writes them again with its own server.
Refs(u) == IF u[2] = "wrk" THEN {snap[lw[u]]["srv"]} \ {NoUnit} ELSE {}
Closure(S) == S \cup UNION {Refs(u) : u \in S}
\* What a worker root referred to when it was created, which a reuse does not change: the
\* reference the operator's record kept before it followed the content (#1719, mutant).
CreationRefs(u) == IF u[2] = "wrk" THEN {snap[u[1]]["srv"]} \ {NoUnit} ELSE {}
CreationClosure(S) == S \cup UNION {CreationRefs(u) : u \in S}

\* A router that holds the IngressRoute of a replaced routes root (stale) serves it: it has
\* the host and priority of the stable one, and Traefik picked it (#1719).
Eff(c) ==
  IF c.stale # NoUnit THEN {c.stale}
  ELSE IF c.w # 0
    THEN IF c.step = 0 THEN {c.from}
         ELSE IF c.step = NSteps THEN {c.to}
         ELSE {c.from, c.to}
    ELSE IF c.stable = NoUnit THEN {} ELSE {c.stable}
\* The IngressRoute left behind when the stable route moves to server to: the one of the routes
\* root it moves from (a router that holds both serves it). One is kept: the one written last
\* before, if any, is the one to's route replaced or is to's own.
StaleAfter(to) ==
  IF On("reroute") /\ cn.stable # to /\ cn.stable # NoUnit THEN cn.stable
  ELSE IF cn.stale = to THEN NoUnit ELSE cn.stale
CurCfg == [w |-> cn.w, step |-> cn.pub, stable |-> cn.stable, from |-> cn.from, to |-> cn.to, stale |-> cn.stale]
Installed == UNION {Eff(rt[x]) : x \in Routers}
InFlightUnits == {q[2] : q \in inflight}
Serving == Installed \cup Eff(CurCfg) \cup InFlightUnits

\* What the operator protects, from its own decision record.
DirectProtected ==
  (SnapUnits(dec.confirmed) \cup SnapUnits(dec.candidate) \cup Eff(CurCfg) \cup {cn.stable}) \ {NoUnit}
\* With GContentProtect the operator protects the roots of each protected revision, which is
\* what their content refers to: a revision's snapshot holds the server its worker leads to.
\* A root it reuses may still hold the objects an earlier revision wrote, which refer to that
\* revision's server; GRewriteFirst keeps every retirement until the confirmed revision wrote
\* them again (Retirable). Without it, the closure over the references a root's record kept
\* from its creation, which a reused root no longer has once it is written again.
OperatorProtected ==
  IF GContentProtect THEN DirectProtected ELSE CreationClosure(DirectProtected)
\* Every root of the confirmed revision holds the objects that revision wrote.
Rewritten == \A v \in SnapUnits(dec.confirmed) : lw[v] = dec.confirmed
\* What must really survive: the operator's roots, the core's ACTIVE revision
\* and everything they reference.
TrueProtected ==
  Closure(DirectProtected \cup Installed \cup InFlightUnits \cup (IF Open THEN SnapUnits(core.active) ELSE {}))

Paused == pz.eff \/ pz.resuming
\* HTTP at zero (sc[u]): iroute, the InterceptorRoute of the app exists (KEDA
\* HTTP add-on 0.16.1); tbl, every ready interceptor replica routes the app's
\* internal route header to the workload; route, where the
\* IngressRoute the operator wrote sends the host ("svc" the Service, "icpt"
\* the interceptor); ir[x], the route router x installed, which lags the
\* written one. The interceptor serves a host it routes only while a
\* ScaledObject with the HTTP trigger can wake the workload (WakeChain): it
\* holds the request and the trigger scales the workload up.
WakeChain(u) == sc[u].chains = 1 /\ ~sc[u].sod /\ sc[u].dep = "present"
Holds(u) == sc[u].tbl /\ sc[u].iroute /\ WakeChain(u)
UsableAt(x, u) == st[u] = "Retained" /\ IF sc[u].ir[x] = "icpt" THEN Holds(u) ELSE sc[u].rep > 0
Usable(u) == \A x \in Routers : UsableAt(x, u)
OnInterceptor(u) == \A x \in Routers : sc[u].ir[x] = "icpt"
OnService(u) == \A x \in Routers : sc[u].ir[x] = "svc"
\* The capacity the served path needs: none while the written route and every
\* router send the host to an interceptor that holds it, otherwise the floor
\* the operator certified. A route written back to the Service needs the floor
\* at once: any router may install it at any moment.
Held(u) == sc[u].route = "icpt" /\ OnInterceptor(u) /\ Holds(u)
Required(u) == IF Held(u) THEN 0 ELSE sc[u].floor
Healthy(u) == u \notin wk.bad

\* Objects of the environment, wherever they live.
EnvObjects ==
  {<<"unit", u>> : u \in {v \in Units : Live(st[v])}}
  \cup {<<"secret", d>> : d \in {e \in Units : secret[e] # NoUnit}}
  \cup (IF cn.w # 0 THEN {<<"weighted", NoUnit>>} ELSE {})
  \cup (IF cn.ar.uid # 0 \/ cn.old.uid # 0 THEN {<<"analysis", NoUnit>>} ELSE {})
  \cup (IF fl.foreign THEN {<<"foreign", NoUnit>>} ELSE {})
AppObjects == {o \in EnvObjects : o[1] # "analysis"}
ExecObjects == {o \in EnvObjects : o[1] = "analysis"}

Dest(u) == IF GExclusiveIssuer THEN u ELSE <<1, "srv">>
FreeSlot == {a \in Attempts : att[a].st = "free"}
NoRun == [uid |-> 0, gen |-> 0, step |-> 0, w |-> 0, done |-> FALSE]
NoAtt == [st |-> "free", prod |-> "op", kind |-> "unit", u |-> NoUnit, rv |-> 0, gen |-> 0, phaseRead |-> "Open",
          lost |-> FALSE, ev |-> "none", next |-> FALSE, nrv |-> 0, adm |-> FALSE, late |-> FALSE, tomb |-> FALSE, ann |-> TRUE]

\* The monitor; each action ends with Mon.
MonFinal == CASE Witness = 1 -> 4 [] Witness = 2 -> 3 [] Witness = 3 -> 4 [] Witness = 4 -> 3
              [] Witness = 5 -> 4 [] Witness = 6 -> 4 [] Witness = 7 -> 5 [] Witness = 8 -> 4
              [] Witness = 9 -> 6 [] Witness = 10 -> 5 [] OTHER -> 0

-----------------------------------------------------------------------------
\* Witness monitors. Each advances on events of its interleaving, tied to the
\* same identities; reaching MonFinal is the trace of the interleaving.

PendCreate(a) == att[a].kind = "unit" /\ att[a].st \in {"admitted", "executing"}
StoredNow(a) == att[a].st # "stored" /\ att'[a].st = "stored"

\* MonEvent(k) is the event that takes the monitor of the witness under check from step
\* k - 1 to step k.
MonEvent(k) ==
  CASE Witness = 1 /\ k = 1 ->
         \* CREATE admitted, closing, storage during closing, namespace finalized after drain
         \E a \in Attempts : PendCreate(a) /\ auth'.phase = "Closing" /\ auth.phase = "Open"
    [] Witness = 1 /\ k = 2 -> \E a \in Attempts : att[a].kind = "unit" /\ StoredNow(a) /\ auth.phase = "Closing"
    [] Witness = 1 /\ k = 3 -> auth.phase = "Closing" /\ auth'.phase = "Drained"
    [] Witness = 1 /\ k = 4 -> ns.app # "Gone" /\ ns'.app = "Gone"
    [] Witness = 2 /\ k = 1 ->
         \* 5xx answered, the same attempt stores later, resolved by reading its UID
         \E a \in Attempts : att[a].st = "admitted" /\ att'[a].st = "executing"
    [] Witness = 2 /\ k = 2 -> \E a \in Attempts : att[a].st = "executing" /\ att'[a].st = "stored"
    [] Witness = 2 /\ k = 3 -> \E a \in Attempts : a \in pend /\ a \notin pend' /\ att[a].st = "stored"
    [] Witness = 3 /\ k = 1 ->
         \* issuance admitted, closing, late storage of the Secret, collected with the namespace
         \E a \in Attempts : att[a].prod = "cm" /\ att[a].st = "sent" /\ att'[a].st = "admitted"
    [] Witness = 3 /\ k = 2 ->
         auth.phase = "Open" /\ auth'.phase = "Closing" /\ \E a \in Attempts : att[a].prod = "cm" /\ att[a].st \in {"admitted", "executing"}
    [] Witness = 3 /\ k = 3 -> \E a \in Attempts : att[a].prod = "cm" /\ StoredNow(a)
    [] Witness = 3 /\ k = 4 -> \E d \in Units : secret[d] # NoUnit /\ secret'[d] = NoUnit /\ ns.app # "Active"
    [] Witness = 4 /\ k = 1 ->
         \* DELETE accepted with a finalizer, reuse of that content refused, removal after
         \E u \in Units : st[u] = "Retiring" /\ st'[u] = "Terminating"
    [] Witness = 4 /\ k = 2 ->
         \E d \in Revs, u \in Units : st[u] = "Terminating" /\ snap[d]["srv"] = NoUnit /\ snap'[d]["srv"] # NoUnit
           /\ u[2] = "srv" /\ Content(u[1], "srv") = Content(d, "srv") /\ snap'[d]["srv"] # u
    [] Witness = 4 /\ k = 3 -> \E u \in Units : st[u] = "Terminating" /\ st'[u] = "Gone"
    [] Witness = 5 /\ k = 1 ->
         \* L1 decides, L2 takes over and writes, L1's late write is refused, L2's stays
         plan["L1"].u = NoUnit /\ plan'["L1"].u # NoUnit
    [] Witness = 5 /\ k = 2 -> auth'.gen = 2 /\ auth.gen = 1
    [] Witness = 5 /\ k = 3 -> auth.applied = 1 /\ auth'.applied = 2
    [] Witness = 5 /\ k = 4 -> plan["L1"].u # NoUnit /\ plan'["L1"].u = NoUnit /\ retired' = retired
    [] Witness = 6 /\ k = 1 ->
         \* KEDA and HPA decide, limits and pause change, both writes land late
         \/ \E u \in Units : sc[u].kd # -1 /\ sc'[u].hd # -1 /\ sc[u].hd = -1
         \/ \E u \in Units : sc[u].hd # -1 /\ sc'[u].kd # -1 /\ sc[u].kd = -1
    [] Witness = 6 /\ k = 2 -> \E u \in Units : sc[u].kd # -1 /\ sc[u].hd # -1 /\ sc'[u].mode # sc[u].mode
    [] Witness = 6 /\ k = 3 -> ~pz.eff /\ pz'.eff /\ \E u \in Units : sc[u].kd # -1 /\ sc[u].hd # -1
    [] Witness = 6 /\ k = 4 -> \E u \in Units : (sc[u].kd # -1 \/ sc[u].hd # -1) /\ sc'[u].kd = -1 /\ sc'[u].hd = -1
    [] Witness = 7 /\ k = 1 ->
         \* 20 certified, 50 published, loss, second loss during recovery, exact recertification of 20, resume
         cn.vstep = 1 /\ cn.pub = 2 /\ cn.w # 0 /\ cn'.w = 0
    [] Witness = 7 /\ k = 2 -> cn.phase = "recovering" /\ cn.w # 0 /\ cn'.w = 0
    [] Witness = 7 /\ k = 3 -> cn'.vgen = cn'.gen /\ cn.vgen # cn.gen /\ cn'.vstep = 1
    [] Witness = 7 /\ k = 4 -> cn.phase = "recovering" /\ cn'.phase = "progress"
    [] Witness = 7 /\ k = 5 -> cn'.vstep = 2 /\ cn.vstep = 1
    [] Witness = 8 /\ k = 1 ->
         \* routers diverge, a request to a draining root, retirement blocked until it ends and every router drains
         rt["R1"] # rt["R2"] /\ \E q \in inflight' \ inflight : q[2] \notin Eff(CurCfg)
    [] Witness = 8 /\ k = 2 -> \E q \in inflight \ inflight' : q[2] \notin Eff(CurCfg)
    [] Witness = 8 /\ k = 3 -> rt'["R1"] = rt'["R2"] /\ rt["R1"] # rt["R2"]
    [] Witness = 8 /\ k = 4 -> retired' # retired
    [] Witness = 9 /\ k = 1 ->
         \* confirmation, answer lost, local failure, restoration, requery, reconciliation
         core.answer = "none" /\ core'.answer = "lost" /\ core'.active # core.active
    [] Witness = 9 /\ k = 2 -> wk'.bad # wk.bad
    [] Witness = 9 /\ k = 3 -> dec.phase = "promoting" /\ dec'.phase = "compensating"
    [] Witness = 9 /\ k = 4 -> dec.phase = "compensating" /\ dec'.phase = "compensated"
    [] Witness = 9 /\ k = 5 -> dec.known = "none" /\ dec'.known = "confirmed"
    [] Witness = 9 /\ k = 6 -> dec'.confirmed # dec.confirmed
    [] Witness = 10 /\ k = 1 ->
         \* A confirmed, B in recovery, C arrives, B's certification refused late, C prepared, C active
         dec.candidate = 2 /\ cn.phase = "progress" /\ cn'.phase = "recovering"
    [] Witness = 10 /\ k = 2 -> core.desired = 2 /\ core'.desired = 3
    [] Witness = 10 /\ k = 3 -> core.cert.rev = 2 /\ core'.answer = "rejected" /\ core.answer = "none"
    [] Witness = 10 /\ k = 4 -> snap[3]["srv"] = NoUnit /\ snap'[3]["srv"] # NoUnit
    [] Witness = 10 /\ k = 5 -> core'.active = 3 /\ core.active # 3
    [] OTHER -> FALSE

MonNext == IF mon < MonFinal /\ MonEvent(mon + 1) THEN mon + 1 ELSE mon

\* WitnessGuide prunes the search of a witness: no event of its interleaving happens before
\* the events that come before it there. A witness configuration checks it as its
\* ACTION_CONSTRAINT, so TLC explores only the behaviors that keep the order (on 600e15aa8
\* witness 10 took 294,949 distinct states with it and 2,420,568 without it).
\*
\* The guide is safe by construction. A witness asks whether one behavior of Spec reaches
\* the end of its interleaving, and a constraint only removes states, so every trace TLC finds
\* under it is a behavior of Spec. A wrong guide can only make the witness unreachable, and
\* then the check fails loudly; it can never hide a violation of a safety or liveness
\* property, because no safety, mutant or progress configuration uses it. The deep profile
\* checks each witness again without the guide.
WitnessGuide == \A k \in 2..MonFinal : mon < k - 1 => ~MonEvent(k)

Mon == mon' = MonNext

-----------------------------------------------------------------------------
Init ==
  /\ auth = [gen |-> 1, applied |-> 1, ver |-> 0, phase |-> "Open"]
  /\ core = [desired |-> IF On("revisions") THEN 1 ELSE NRev, delivered |-> IF On("revisions") THEN 1 ELSE NRev,
             req |-> [id |-> 0, rev |-> 0, valid |-> FALSE],
             cert |-> [req |-> 0, rev |-> 0, gen |-> 0, w |-> 0, on |-> FALSE],
             active |-> 1, answer |-> "none",
             terminal |-> [r \in Revs |-> IF r = 1 THEN "active" ELSE "none"],
             deleting |-> FALSE, held |-> FALSE]
  /\ dec = [confirmed |-> 1, candidate |-> 0, phase |-> "idle", known |-> "none", ab |-> 0]
  /\ plan = [l \in Leaders |-> [ver |-> 0, u |-> NoUnit]]
  /\ st = [u \in Units |-> IF u[1] = 1 THEN "Retained" ELSE "none"]
  /\ retired = {}
  /\ snap = [r \in Revs |-> [c \in Comps |-> IF r = 1 THEN <<1, c>> ELSE NoUnit]]
  /\ urv = [u \in Units |-> IF u[1] = 1 THEN 1 ELSE 0]
  /\ lw = [u \in Units |-> u[1]]
  /\ cn = [phase |-> "idle", w |-> 0, wNext |-> 0, wrv |-> 0, pub |-> 0,
           patch |-> [on |-> FALSE, w |-> 0, rv |-> 0, step |-> 0],
           vstep |-> -1, vgen |-> 0, frozen |-> -1, gen |-> 0,
           ev |-> [stage |-> 0, w |-> 0, gen |-> 0, step |-> 0],
           ar |-> NoRun, old |-> NoRun, res |-> NoRun, arNext |-> 0,
           stable |-> <<1, "srv">>, from |-> NoUnit, to |-> NoUnit, losses |-> 0, stale |-> NoUnit]
  /\ rt = [x \in Routers |-> [w |-> 0, step |-> 0, stable |-> <<1, "srv">>, from |-> NoUnit, to |-> NoUnit, stale |-> NoUnit]]
  /\ inflight = {}
  /\ sc = [u \in Units |-> [rep |-> IF u[1] = 1 THEN 2 ELSE 0, mode |-> "manual",
                            kd |-> -1, hd |-> -1, gen |-> 0, srv |-> 0, kdv |-> 0, hdv |-> 0,
                            ka |-> -1, ha |-> -1, hr |-> FALSE,
                            floor |-> IF u[1] = 1 THEN 2 ELSE 0,
                            chains |-> IF u[1] = 1 THEN 1 ELSE 0,
                            target |-> u, iroute |-> FALSE, tbl |-> FALSE, route |-> "svc", ir |-> [x \in Routers |-> "svc"], fs |-> FALSE, min0 |-> FALSE,
                            dep |-> "present", cr |-> -1, cu |-> FALSE, sod |-> FALSE,
                            od |-> -1, odv |-> 0, oa |-> -1, ou |-> FALSE]]
  /\ pz = [req |-> FALSE, eff |-> FALSE, cert |-> FALSE, resuming |-> FALSE]
  /\ att = [a \in Attempts |-> NoAtt]
  /\ pend = {}
  /\ rsv = [on |-> FALSE, a |-> 0, ver |-> 0, pend |-> {}]
  /\ secret = [d \in Units |-> IF d = <<1, "srv">> /\ On("issuance") THEN <<1, "srv">> ELSE NoUnit]
  /\ ns = [app |-> "Active", exec |-> "Active", listed |-> {}, verified |-> FALSE, cleaned |-> {}]
  /\ wk = [active |-> <<1, "wrk">>, bad |-> {}, failed |-> {},
          vals |-> [u \in Units |-> IF u = <<1, "wrk">> THEN 1 ELSE 0]]
  /\ fl = [foreign |-> ~GExclusiveNamespace, foreignHit |-> FALSE, leaked |-> FALSE,
           stale |-> FALSE, ack |-> FALSE, reserve |-> TRUE, tomb |-> FALSE, renewed |-> {}, held |-> {}, fails |-> 0,
           dconf |-> FALSE, dlate |-> FALSE, dseen |-> FALSE]
  /\ mon = 0

-----------------------------------------------------------------------------
\* Core API and agent.

\* A newer intent ends the operation of the current one, when it is still in
\* flight, as superseded: the core runs one operation at a time.
AgentAdvance ==
  /\ On("revisions") /\ core.desired < NRev /\ ~core.deleting
  /\ core' = [core EXCEPT !.desired = @ + 1, !.req.valid = FALSE,
                          !.terminal[core.desired] = IF @ = "none" THEN "superseded" ELSE @]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

Deliver ==
  /\ core.delivered < core.desired
  /\ core' = [core EXCEPT !.delivered = core.desired]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The core issues a certification request bound to the current intent.
IssueRequest ==
  /\ ~core.req.valid /\ ~core.deleting /\ core.active # core.desired
  /\ core.terminal[core.desired] = "none"
  /\ core' = [core EXCEPT !.req = [id |-> @.id + 1, rev |-> core.desired, valid |-> TRUE]]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The cell's certification is truthful when it is produced, and it gives the
\* candidate no public traffic of its own (#1715): outside a canary the
\* candidate's server answers through its own instance, with the stable route
\* still on the confirmed revision; in a canary it serves 100% on every router
\* through the weighted route, the one public path to a revision the core has
\* not activated. Its worker runs healthy.
CandidateServes ==
  /\ dec.candidate # 0
  /\ IF On("canary")
       THEN /\ cn.w # 0 /\ cn.pub = NSteps /\ cn.vstep = NSteps
            /\ \A x \in Routers : Eff(rt[x]) = {SrvOf(dec.candidate)}
       ELSE /\ Usable(SrvOf(dec.candidate))
            /\ GStableAfterActive => cn.stable = SrvOf(dec.confirmed)
  /\ wk.active = WrkOf(dec.candidate) /\ Healthy(WrkOf(dec.candidate))

\* The dry run of the deferred objects passes (Applier.DeferredRefusal). Without
\* GRecheckDeferred, a revision the core already holds a certification of, and whose
\* status reports nothing, is certified again without it.
DeferredClear ==
  \/ ~fl.dconf
  \/ ~GRecheckDeferred /\ core.cert.on /\ core.cert.rev = dec.candidate /\ ~core.held

Certify ==
  /\ ~On("status")
  /\ Open /\ dec.phase = "promoting" /\ CandidateServes
  /\ GCertifyDeferred => DeferredClear
  /\ core.req.valid /\ dec.known # "confirmed"
  /\ GActivationIntent => core.req.rev = dec.candidate
  /\ core.cert.req # core.req.id
  /\ core' = [core EXCEPT !.cert = [req |-> core.req.id, rev |-> dec.candidate, gen |-> cn.gen, w |-> cn.w, on |-> TRUE],
                          !.answer = "none", !.held = FALSE]
  /\ dec' = [dec EXCEPT !.known = "none"]
  \* A new certification is decided here: an object held from now on is held after it.
  /\ fl' = [fl EXCEPT !.dlate = FALSE]
  /\ UNCHANGED <<auth, plan, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, wk>>
  /\ Mon

\* Activation transaction of the core: the request is current, the evidence
\* answers it and is for the current intent. The answer to the cell can be lost.
CertAcceptable ==
  /\ core.cert.on /\ core.req.valid /\ ~core.deleting
  /\ GCertCurrent => core.cert.req = core.req.id
  /\ GActivationIntent => core.cert.rev = core.desired

ApiConfirm ==
  /\ CertAcceptable /\ core.answer = "none"
  /\ \E ans \in {"confirmed", "lost"} :
       core' = [core EXCEPT !.active = core.cert.rev, !.req.valid = FALSE,
                            !.terminal[core.cert.rev] = "active", !.answer = ans]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

ApiReject ==
  /\ core.cert.on /\ core.answer = "none" /\ ~CertAcceptable
  /\ \E ans \in {"rejected", "lost"} : core' = [core EXCEPT !.answer = ans, !.cert.on = FALSE]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The core ends the operation in flight without an activation: the user cancelled
\* it (delivery_finish_operation with cancelled), or its progress deadline ran out.
\* The API does not end an operation on its deadline yet: until it does, a candidate
\* whose operation never ends is held, and progress-resolve-without-deadline shows
\* that the cell then waits for good. It takes the environment's lock as the activation does, so
\* only one of them ends the operation. No instant is special: it may happen at
\* any point of the operation, a certification in flight included.
ApiFail ==
  /\ On("deadline") /\ core.terminal[core.desired] = "none" /\ core.active # core.desired
  /\ core' = [core EXCEPT !.terminal[core.desired] = "failed", !.req.valid = FALSE]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The cell reports a finished compensation; the core records the terminal
\* result of the intent (the compensatory revision keeps the confirmed content).
RecordCompensation ==
  /\ dec.phase = "abandoned"
  /\ LET r == dec.ab IN
       core' = IF core.terminal[r] = "none"
                 THEN [core EXCEPT !.terminal[r] = IF r = core.desired THEN "compensated" ELSE "superseded",
                                   !.req.valid = IF r = core.desired THEN FALSE ELSE @]
                 ELSE core
  /\ dec' = [dec EXCEPT !.phase = "idle", !.ab = 0]
  /\ UNCHANGED <<auth, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The observation session is lost: the request is void, a new one follows.
InvalidateRequest ==
  /\ core.req.valid /\ core.req.id < NRev + 1
  /\ core' = [core EXCEPT !.req.valid = FALSE]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

CoreDelete ==
  /\ On("deletion") /\ ~core.deleting
  /\ core' = [core EXCEPT !.deleting = TRUE, !.req.valid = FALSE]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

-----------------------------------------------------------------------------
\* The write barrier (B9). Every creation, the operator's patch of an existing
\* object and cert-manager's Secret are attempts: the webhook admits each one
\* by a conditional update of the record, the API server stores, refuses,
\* answers 5xx while still running, or dies; a pending attempt leaves the
\* record only on evidence of that same attempt, by a conditional update.

Send(kind, prod, u) ==
  \E a \in FreeSlot :
    att' = [att EXCEPT ![a] = [st |-> "sent", prod |-> prod, kind |-> kind, u |-> u,
                               rv |-> IF kind \in UpdateKinds THEN urv[u] ELSE 0,
                               gen |-> auth.gen, phaseRead |-> auth.phase, lost |-> FALSE, ev |-> "none",
                               next |-> FALSE, nrv |-> 0, adm |-> FALSE, late |-> FALSE, tomb |-> FALSE, ann |-> TRUE]]

Pending(kind, u) == \E a \in Attempts : att[a].kind = kind /\ att[a].u = u /\ att[a].st # "free"

\* The webhook admits on the record's current phase and generation; a write
\* that adds a dependent (the Secret of a Certificate) needs a live owner.
Admissible(a) ==
  /\ IF GBarrierCAS THEN Open ELSE att[a].phaseRead = "Open"
  /\ att[a].gen = auth.gen
  /\ GAdmitLiveOwner /\ att[a].kind = "secret" => st[att[a].u] \in {"Preparing", "Retained"}

Admit(a) ==
  /\ att[a].st = "sent" /\ Admissible(a)
  /\ att' = [att EXCEPT ![a].st = "admitted"]
  \* Mutant: the status write passes the webhook without staying pending
  \* (a registration that leaves the status subresource out).
  /\ pend' = IF att[a].kind = "status" /\ ~GStatusFenced THEN pend ELSE pend \cup {a}
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

Deny(a) ==
  /\ att[a].st = "sent" /\ ~Admissible(a)
  /\ att' = [att EXCEPT ![a].st = "refused"]
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* A 5xx while the handler still runs: the client loses the answer. Taking
\* the 5xx as evidence is the mutant.
Timeout(a) ==
  /\ att[a].st = "admitted"
  /\ att' = [att EXCEPT ![a].st = "executing", ![a].lost = TRUE,
                        ![a].ev = IF ~GNo5xxProof \/ (GAdmissionAnswer /\ ~GAdmissionShape /\ att[a].prod = "op")
                                    THEN "5xx" ELSE @]
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* A request of a handoff that fails without storing takes one of the
\* MaxOpFailures the environment has: each retry is admitted again, and the
\* record's version would otherwise grow without bound (a progress
\* configuration has no view to abstract it).
OpHandoff(a) == On("handoff") /\ att[a].prod = "op" /\ att[a].kind \in UpdateKinds
OpFail(a) ==
  IF OpHandoff(a)
    THEN fl.fails < MaxOpFailures /\ fl' = [fl EXCEPT !.fails = @ + 1]
    ELSE UNCHANGED fl

Crash(a) ==
  /\ att[a].st \in {"admitted", "executing"}
  /\ att' = [att EXCEPT ![a].st = "dead", ![a].lost = TRUE]
  /\ OpFail(a)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* A server root created while a pause is effective starts at zero replicas:
\* its ScaledObject carries the pause from the start.
NewReplicas == IF GCreatePaused /\ pz.eff THEN 0 ELSE 2

Gone == ns.app = "Gone" \/ auth.phase = "Deleted"
Running(a) == att[a].st \in {"admitted", "executing"}
LateStore(a) == fl' = [fl EXCEPT !.leaked = @ \/ Gone, !.stale = @ \/ att[a].gen < auth.applied]

\* Storage of a creation of a server root.
StoreUnit(a) ==
  /\ Running(a) /\ att[a].kind = "unit"
  /\ LET u == att[a].u IN
       IF st[u] = "none"
         THEN /\ att' = [att EXCEPT ![a].st = "stored"]
              /\ st' = [st EXCEPT ![u] = "Preparing"]
              /\ urv' = [urv EXCEPT ![u] = 1]
              /\ sc' = [sc EXCEPT ![u] = [@ EXCEPT !.rep = NewReplicas, !.floor = 2, !.chains = 1, !.target = u]]
              /\ LateStore(a)
         ELSE /\ att' = [att EXCEPT ![a].st = "refused"]
              /\ UNCHANGED <<st, urv, sc, fl>>
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, retired, snap, lw, cn, trafVars, pz, secret, ns, wk>>
  /\ Mon

\* A patch of an existing object, conditional on its resourceVersion. The
\* operator sends a patch only when a dry run shows it changes the object
\* (Writer.Apply), so a stored patch always moves the resourceVersion.
StoreUpdate(a) ==
  /\ Running(a) /\ att[a].kind = "update"
  /\ LET u == att[a].u IN
       IF urv[u] = att[a].rv /\ st[u] \in {"Preparing", "Retained"}
         THEN /\ att' = [att EXCEPT ![a].st = "stored"]
              /\ urv' = [urv EXCEPT ![u] = @ + 1]
              \* Under the handoff the apply's attempt holds what it stored until
              \* the rename back, with or without a rename before it.
              /\ fl' = [fl EXCEPT !.leaked = @ \/ Gone, !.stale = @ \/ att[a].gen < auth.applied,
                                  !.held = IF OpHandoff(a) THEN @ \cup {<<u, att[a].gen>>} ELSE @]
         ELSE /\ att' = [att EXCEPT ![a].st = "refused"]
              /\ UNCHANGED <<urv, fl>>
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, st, retired, snap, lw, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* Creation of the weighted object (start of the canary or its recovery).
StoreWeighted(a) ==
  /\ Running(a) /\ att[a].kind = "weighted"
  /\ IF cn.w = 0 /\ cn.phase \in {"starting", "recovering"}
       THEN /\ att' = [att EXCEPT ![a].st = "stored", ![a].rv = cn.wNext + 1]
            /\ cn' = [cn EXCEPT !.w = cn.wNext + 1, !.wNext = @ + 1, !.wrv = 1, !.pub = 0,
                                !.phase = IF @ = "starting" THEN "progress" ELSE @]
            /\ LateStore(a)
       ELSE /\ att' = [att EXCEPT ![a].st = "refused"]
            /\ UNCHANGED <<cn, fl>>
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* cert-manager stores the Secret of a root's Certificate, owner reference set.
StoreSecret(a) ==
  /\ Running(a) /\ att[a].kind = "secret"
  /\ LET u == att[a].u
         d == Dest(u) IN
       /\ att' = [att EXCEPT ![a].st = "stored"]
       /\ secret' = [secret EXCEPT ![d] = u]
       /\ fl' = [fl EXCEPT !.leaked = @ \/ Gone, !.stale = @ \/ att[a].gen < auth.applied,
                           !.foreignHit = @ \/ (secret[d] \notin {NoUnit, u} /\ Live(st[secret[d]]))]
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, ns, wk>>
  /\ Mon

\* With "status": the certification is the operator's write of the release's
\* status, decided on what the current leader sees and sent as an attempt;
\* the attempt carries the request (rv), the revision (u) and the canary
\* generation (nrv) it certifies. It reaches the core only once stored.
CertifySend ==
  /\ On("status") /\ Open /\ Writer /\ dec.phase = "promoting" /\ CandidateServes
  /\ core.req.valid /\ dec.known # "confirmed"
  /\ GActivationIntent => core.req.rev = dec.candidate
  /\ core.cert.req # core.req.id
  /\ GCertifyDeferred => DeferredClear
  /\ ~Pending("status", <<dec.candidate, "srv">>)
  /\ \E a \in FreeSlot :
       att' = [att EXCEPT ![a] = [NoAtt EXCEPT !.st = "sent", !.kind = "status", !.u = <<dec.candidate, "srv">>,
                                               !.rv = core.req.id, !.nrv = cn.gen, !.gen = auth.gen,
                                               !.phaseRead = auth.phase]]
  \* A new certification is decided here: an object held from now on is held after it.
  /\ fl' = [fl EXCEPT !.dlate = FALSE]
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* The API server stores the status write; a late one is a stale mutation.
StoreStatus(a) ==
  /\ Running(a) /\ att[a].kind = "status"
  /\ att' = [att EXCEPT ![a].st = "stored"]
  /\ core' = [core EXCEPT !.cert = [req |-> att[a].rv, rev |-> att[a].u[1], gen |-> att[a].nrv, w |-> 0, on |-> TRUE],
                          !.answer = "none", !.held = FALSE]
  /\ dec' = [dec EXCEPT !.known = "none"]
  /\ LateStore(a)
  /\ UNCHANGED <<auth, pend, rsv, plan, unitVars, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

Refuse(a) ==
  /\ att[a].st = "admitted"
  /\ att' = [att EXCEPT ![a].st = "refused"]
  /\ OpFail(a)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* The admission chain refuses the request after the barrier recorded it: a
\* later webhook fails (failure policy Fail). The API server answers 500 with
\* the dispatcher's "failed calling webhook" before storage runs, so the
\* request is never stored. Only the writer that sent it sees that answer.
RefuseAtAdmission(a) ==
  /\ att[a].st = "admitted"
  /\ att' = [att EXCEPT ![a].st = "refused", ![a].adm = TRUE]
  /\ OpFail(a)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* The barrier's own answer never reaches the API server: the webhook dies, or
\* its record write is slow and the call times out. The API server refuses the
\* request the same way, while the barrier's write of the attempt may still
\* land (late): it is a separate step, LateAdmit, which may come after the
\* operator settled the answer. The audit log has no annotation of the barrier
\* for such a request (ann).
AnswerLost(a) ==
  /\ att[a].st = "sent" /\ Admissible(a)
  /\ att' = [att EXCEPT ![a].st = "refused", ![a].adm = TRUE, ![a].late = TRUE, ![a].ann = FALSE]
  /\ OpFail(a)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* The barrier's late record write, conditional on the record it reads like any
\* admission: refused on a tombstone of the attempt (GTombstone).
LateAdmit(a) ==
  /\ att[a].late
  /\ att' = [att EXCEPT ![a].late = FALSE]
  /\ IF Admissible(a) /\ ~(GTombstone /\ att[a].tomb)
       THEN /\ pend' = pend \cup {a}
            /\ auth' = [auth EXCEPT !.ver = @ + 1]
       ELSE UNCHANGED <<pend, auth>>
  /\ UNCHANGED <<rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* Or the late write never lands: the barrier dies, or its update fails.
LateDrop(a) ==
  /\ att[a].late
  /\ att' = [att EXCEPT ![a].late = FALSE]
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* The operator settles an admission refusal once, when it gets the answer: an
\* attempt not on record leaves the record unchanged, and the answer is spent.
\* With GTombstone the settlement writes the attempt's tombstone, conditional on
\* the record it read, like every write of the record.
SettleAbsent(a) ==
  /\ att[a].adm /\ att[a].prod = "op" /\ att[a].ev = "answer" /\ a \notin pend /\ ~rsv.on
  /\ att' = [att EXCEPT ![a].ev = "none", ![a].lost = TRUE, ![a].tomb = GTombstone]
  /\ auth' = IF GTombstone THEN [auth EXCEPT !.ver = @ + 1] ELSE auth
  /\ UNCHANGED <<pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* Evidence that ends an attempt (plan section 4.3). The API server's internal
\* result (att[a].st) is never read by the resolution: only evidence an
\* observer gets is, recorded in att[a].ev by the action that produces it.
\*   "answer"        the terminal answer of this attempt reached the client
\*   "uid"           a consistent read finds the object with the UID the
\*                   webhook recorded for this attempt (only the attempt that
\*                   stored a creation has that UID; the others are refused)
\*   "precondition"  the resourceVersion a patch was conditional on moved
\*   "audit"         the audit log holds the attempt's terminal event; it
\*                   exists eventually only under AssumeEvidence
\* The other values are wrong proofs, produced only by mutants.
SetEv(a, e) == att' = [att EXCEPT ![a].ev = e]
EvidenceUnchanged == UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>

\* An admission refusal is evidence only for the operator, which sent the
\* request and reads its answer, and only with GAdmissionAnswer (FALSE is the
\* code before #1246, which takes no 5xx at all).
DeliverResult(a) ==
  /\ att[a].st \in {"stored", "refused"} /\ ~att[a].lost /\ att[a].ev = "none"
  /\ att[a].adm => (GAdmissionAnswer /\ att[a].prod = "op")
  /\ SetEv(a, "answer") /\ EvidenceUnchanged /\ Mon

\* The object this attempt created, found by the UID recorded for it (for the
\* weighted object and the AnalysisRun the attempt keeps that identity in rv).
CreatedPresent(a) ==
  CASE att[a].kind = "unit"     -> st[att[a].u] \in {"Preparing", "Retained", "Retiring", "Terminating"}
    [] att[a].kind = "weighted" -> cn.w = att[a].rv
    [] att[a].kind = "analysis" -> cn.ar.uid = att[a].rv
    [] att[a].kind = "secret"   -> secret[Dest(att[a].u)] = att[a].u
    [] OTHER                    -> FALSE

ReadUID(a) ==
  /\ att[a].kind \notin UpdateKinds /\ att[a].st = "stored" /\ att[a].ev = "none" /\ CreatedPresent(a)
  /\ SetEv(a, "uid") /\ EvidenceUnchanged /\ Mon

PreconditionMoved(a) ==
  /\ att[a].kind \in UpdateKinds /\ att[a].st # "free" /\ att[a].ev = "none" /\ urv[att[a].u] # att[a].rv
  /\ SetEv(a, "precondition") /\ EvidenceUnchanged /\ Mon

\* A controller's attempt ends on its audit event only with the barrier's
\* annotation, which a request whose barrier answer was lost does not carry.
AuditEvidence(a) ==
  /\ AssumeEvidence /\ att[a].st \in {"stored", "refused", "dead"} /\ att[a].ev = "none"
  /\ att[a].ann \/ att[a].prod = "op"
  /\ SetEv(a, "audit") /\ EvidenceUnchanged /\ Mon

\* Mutant: a read before the storage finds no object and takes it as proof.
ReadAbsent(a) ==
  /\ ~GReadAfterStore /\ att[a].kind = "unit" /\ Running(a) /\ st[att[a].u] = "none" /\ att[a].ev = "none"
  /\ SetEv(a, "absent") /\ EvidenceUnchanged /\ Mon

\* Mutant: the UID of the object that existed before a patch taken as proof.
ReadPreexisting(a) ==
  /\ ~GUpdateProof /\ att[a].kind = "update" /\ Running(a) /\ st[att[a].u] = "Retained" /\ att[a].ev = "none"
  /\ SetEv(a, "preexisting") /\ EvidenceUnchanged /\ Mon

OwnProof(a) == att[a].ev # "none"
Proof(a) ==
  \/ OwnProof(a)
  \/ ~GEvidenceSameAttempt /\ \E b \in Attempts \ {a} :
        att[b].kind = att[a].kind /\ att[b].u = att[a].u /\ att[b].ev # "none"

ResolveRead(a) ==
  /\ a \in pend /\ ~rsv.on /\ Proof(a)
  /\ rsv' = [on |-> TRUE, a |-> a, ver |-> auth.ver, pend |-> pend]
  /\ UNCHANGED <<auth, att, pend, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

ResolveWrite ==
  /\ rsv.on
  /\ IF ~GResolveCAS \/ rsv.ver = auth.ver
       THEN /\ pend' = rsv.pend \ {rsv.a}
            /\ auth' = [auth EXCEPT !.ver = @ + 1]
       ELSE UNCHANGED <<pend, auth>>
  /\ UNCHANGED att
  /\ rsv' = [on |-> FALSE, a |-> 0, ver |-> 0, pend |-> {}]
  /\ UNCHANGED <<coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* The client retries a creation whose answer was a 5xx or never came: a new,
\* distinguishable attempt for the same object.
RetryCreate(a) ==
  /\ On("b9") /\ att[a].kind = "unit" /\ att[a].st \in {"executing", "dead"}
  /\ st[att[a].u] = "none" /\ FreeSlot # {}
  /\ \A b \in Attempts \ {a} : ~(att[b].kind = "unit" /\ att[b].st \in {"sent", "admitted"})
  /\ Send("unit", "op", att[a].u)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* The handoff (#1247). The operator decides on what it knows: the record (an
\* attempt it holds open may still store), the requests of its own generation
\* it still waits on, and the answers it received. An entry is held from the
\* rename that stored it to the rename back that stored.
Busy(u) ==
  \E a \in Attempts : /\ att[a].u = u /\ att[a].kind \in UpdateKinds
                     /\ \/ a \in pend
                        \/ att[a].st = "sent" /\ att[a].gen = auth.gen
EntryHeld(u) == \E g \in 1..2 : <<u, g>> \in fl.held
\* A rename whose stored answer the operator received, whose apply it has not
\* sent.
RenameAnswered(a, u) ==
  att[a].kind = "rename" /\ att[a].u = u /\ att[a].st = "stored" /\ att[a].ev = "answer" /\ ~att[a].next

\* An attempt out of the record whose execution ended frees its slot. The
\* API server's execution does not depend on the record: a resolution only
\* removes the pending entry.
Forget(a) ==
  /\ att[a].st \in {"refused", "stored", "dead"} /\ a \notin pend /\ ~(rsv.on /\ rsv.a = a)
  \* A slot is the attempt's ID: it is not taken again while the barrier's
  \* write of the attempt may still land.
  /\ ~att[a].late
  \* The operator still holds the answer of a rename whose apply it has to
  \* send; a new generation no longer does.
  /\ ~(RenameAnswered(a, att[a].u) /\ att[a].gen = auth.gen)
  /\ att' = [att EXCEPT ![a] = NoAtt]
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* The operator patches the confirmed server's root (a configuration change).
SendUpdate ==
  /\ On("update") /\ Open /\ Writer /\ FreeSlot # {}
  /\ LET u == SrvOf(dec.confirmed) IN
       /\ st[u] = "Retained" /\ ~Pending("update", u) /\ urv[u] <= 2
       /\ IF On("handoff")
            THEN /\ ~Busy(u) /\ ~EntryHeld(u) /\ ~\E a \in Attempts : RenameAnswered(a, u) /\ att[a].gen = auth.gen
                 \* A rename when the stable manager holds fields to hand over;
                 \* otherwise the apply goes alone, on the version read.
                 /\ \/ Send("rename", "op", u)
                    \/ Send("update", "op", u)
            ELSE Send("update", "op", u)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* Another writer of the object (the autoscaler on the replica count, or a
\* person) moves its resourceVersion between two requests of a handoff. It
\* takes from the same budget as the failures, so progress is still checked
\* on a finite graph.
ForeignWrite(u) ==
  /\ On("handoff") /\ fl.fails < MaxOpFailures /\ st[u] \in {"Preparing", "Retained"}
  /\ urv' = [urv EXCEPT ![u] = @ + 1]
  /\ fl' = [fl EXCEPT !.fails = @ + 1]
  /\ UNCHANGED <<auth, att, pend, rsv, coreVars, decVars, st, retired, snap, lw, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* Step 1 stored: the entry is the attempt's. The answer carries the new
\* resourceVersion (nrv), on which the apply is conditional; rv stays the
\* version the rename was conditional on, whose move is its evidence.
StoreRename(a) ==
  /\ Running(a) /\ att[a].kind = "rename"
  /\ LET u == att[a].u IN
       IF urv[u] = att[a].rv /\ st[u] \in {"Preparing", "Retained"}
         THEN /\ att' = [att EXCEPT ![a].st = "stored", ![a].nrv = urv[u] + 1]
              /\ urv' = [urv EXCEPT ![u] = @ + 1]
              /\ fl' = [fl EXCEPT !.held = @ \cup {<<u, att[a].gen>>}]
         ELSE /\ att' = [att EXCEPT ![a].st = "refused"]
              /\ UNCHANGED <<urv, fl>>
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, st, retired, snap, lw, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* Step 2 sent: the apply, conditional on the resourceVersion step 1 returned.
SendApply(a) ==
  /\ On("handoff") /\ Open /\ Writer /\ FreeSlot # {}
  /\ RenameAnswered(a, att[a].u) /\ att[a].gen = auth.gen /\ ~Busy(att[a].u)
  /\ \E b \in FreeSlot :
       att' = [att EXCEPT ![a].next = TRUE,
                          ![b] = [st |-> "sent", prod |-> "op", kind |-> "update", u |-> att[a].u, rv |-> att[a].nrv,
                                  gen |-> auth.gen, phaseRead |-> auth.phase, lost |-> FALSE, ev |-> "none",
                                  next |-> FALSE, nrv |-> 0, adm |-> FALSE, late |-> FALSE, tomb |-> FALSE, ann |-> TRUE]]
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* Step 3 sent, on a fresh read: the rename back, once the record holds no
\* request of the handoff open, the operator waits on none, and no stored
\* rename waits for its apply. It follows an apply stored or refused, a
\* rename whose answer was lost and then resolved, and a rename back refused
\* on a moved resourceVersion. An entry an older generation left held is the
\* new generation's to hand back (recovery).
SendBack(u) ==
  /\ On("handoff") /\ Open /\ Writer /\ FreeSlot # {}
  /\ \E g \in 1..2 :
       /\ <<u, g>> \in fl.held
       /\ g = auth.gen => GRenameBack
       /\ g < auth.gen => GRecoverHeld
  /\ ~Busy(u) /\ ~\E a \in Attempts : RenameAnswered(a, u) /\ att[a].gen = auth.gen
  /\ Send("back", "op", u)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* Step 3 stored: the stable manager holds the operator's fields again.
\* Neither rename changes a field value, so neither is a stale mutation.
StoreBack(a) ==
  /\ Running(a) /\ att[a].kind = "back"
  /\ LET u == att[a].u IN
       IF urv[u] = att[a].rv /\ st[u] \in {"Preparing", "Retained"}
         THEN /\ att' = [att EXCEPT ![a].st = "stored"]
              /\ urv' = [urv EXCEPT ![u] = @ + 1]
              /\ fl' = [fl EXCEPT !.held = {h \in @ : h[1] # u}]
         ELSE /\ att' = [att EXCEPT ![a].st = "refused"]
              /\ UNCHANGED <<urv, fl>>
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, st, retired, snap, lw, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* Cleanup during closing rewrites the root (finalizer removal), which also
\* invalidates the precondition of any older patch.
CleanupPatch(u) ==
  /\ On("deletion") /\ auth.phase = "Closing" /\ st[u] \in {"Preparing", "Retained"}
  /\ u \notin ns.cleaned
  /\ urv' = [urv EXCEPT ![u] = @ + 1]
  /\ ns' = [ns EXCEPT !.cleaned = @ \cup {u}]
  /\ UNCHANGED <<auth, coreVars, decVars, st, retired, snap, lw, cn, trafVars, scaleVars, barVars, secret, wk, fl>>
  /\ Mon

\* cert-manager issues the Secret of a server root.
Issue(u) ==
  /\ On("issuance") /\ u[2] = "srv" /\ st[u] \in {"Preparing", "Retained"}
  /\ ~Pending("secret", u) /\ FreeSlot # {}
  \* first issuance, or one renewal
  /\ secret[Dest(u)] # u \/ u \notin fl.renewed
  /\ fl' = [fl EXCEPT !.renewed = IF secret[Dest(u)] = u THEN @ \cup {u} ELSE @]
  /\ Send("secret", "cm", u)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* The garbage collector deletes a Secret whose owner is terminating or gone.
CollectSecret(d) ==
  /\ secret[d] # NoUnit /\ st[secret[d]] \in {"Terminating", "Gone", "none"}
  /\ secret' = [secret EXCEPT ![d] = NoUnit]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, ns, wk, fl>>
  /\ Mon

-----------------------------------------------------------------------------
\* Revisions, roots and leaders.

\* A component reuses a retained root of the same content, never a retiring
\* one; otherwise a fresh identity.
ReuseFor(d, c) ==
  {v \in Units : v[2] = c /\ v[1] < d /\ Content(v[1], c) = Content(d, c)
                 /\ IF GFreshIdentity THEN st[v] = "Retained" /\ \A w \in Refs(v) : st[w] = "Retained"
                                       ELSE st[v] # "none"}
UnitFor(d, c) == IF ReuseFor(d, c) # {} THEN CHOOSE v \in ReuseFor(d, c) : TRUE ELSE <<d, c>>

Prepare ==
  /\ Open /\ Writer /\ dec.phase = "idle" /\ dec.candidate = 0
  /\ core.delivered > dec.confirmed /\ core.terminal[core.delivered] = "none"
  /\ core.delivered # core.active
  /\ LET d == core.delivered
         s == [c \in Comps |-> UnitFor(d, c)]
         fresh(c) == s[c] = <<d, c>> IN
       /\ snap[d]["srv"] = NoUnit
       /\ snap' = [snap EXCEPT ![d] = s]
       /\ dec' = [dec EXCEPT !.candidate = d, !.phase = "preparing", !.known = "none"]
       \* The worker is created directly; the server root through the barrier
       \* when it is on (one producer per class of effect).
       /\ IF fresh("srv") /\ On("b9")
            THEN /\ FreeSlot # {} /\ Send("unit", "op", s["srv"])
                 /\ st' = [st EXCEPT ![s["wrk"]] = IF fresh("wrk") THEN "Retained" ELSE @]
                 /\ sc' = [sc EXCEPT ![s["wrk"]] = IF fresh("wrk") THEN [@ EXCEPT !.chains = 1, !.target = s["wrk"]] ELSE @]
            ELSE /\ st' = [u \in Units |-> IF (u = s["srv"] /\ fresh("srv")) \/ (u = s["wrk"] /\ fresh("wrk"))
                                                THEN "Retained" ELSE st[u]]
                 /\ sc' = [u \in Units |-> IF (u = s["srv"] /\ fresh("srv")) \/ (u = s["wrk"] /\ fresh("wrk"))
                                                THEN [sc[u] EXCEPT !.rep = IF u[2] = "srv" THEN NewReplicas ELSE 0, !.floor = IF u[2] = "srv" THEN 2 ELSE 0,
                                                                   !.chains = 1, !.target = u]
                                                ELSE sc[u]]
                 /\ UNCHANGED att
       /\ urv' = [u \in Units |-> IF st[u] = "none" /\ u \in {s["srv"], s["wrk"]} THEN 1 ELSE urv[u]]
       \* An object the candidate writes on the worker root it shares with the confirmed
       \* revision may already be held by another owner (dconf). Only a root the confirmed
       \* revision has is shared (sharedRoots): a fresh root, or one reused from an
       \* abandoned candidate, is not.
       /\ \E c \in (IF On("held") /\ s["wrk"] = WrkOf(dec.confirmed) THEN BOOLEAN ELSE {FALSE}) :
            fl' = [fl EXCEPT !.dconf = c, !.dlate = FALSE, !.dseen = c]
       \* A fresh worker root runs the candidate's values from its first object. On one
       \* the candidate reuses, this module takes its values to land with the
       \* confirmation: the cell's pass writes them earlier and the restore of an
       \* abandoned candidate takes them back, with what only the candidate put there
       \* (#1710), which DependentDelete.tla checks.
       /\ wk' = [wk EXCEPT !.bad = IF Feasible THEN @ ELSE @ \cup {s["wrk"]},
                           !.vals = IF fresh("wrk") THEN [@ EXCEPT ![s["wrk"]] = d] ELSE @]
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  \* A new candidate's status says nothing yet about its deferred objects.
  /\ core' = [core EXCEPT !.held = FALSE]
  /\ UNCHANGED <<plan, retired, lw, cn, trafVars, pz, pend, rsv, secret, ns>>
  /\ Mon

\* A pass of revision d writes the objects of a root it reuses again, with what d's content
\* refers to: from then on they reference d's server, not the one of the revision that wrote
\* them before (releaseapply, celldelivery.Rewrite), and the record's references of the root
\* are d's (which ReuseFor reads through Refs). A pass writes only live roots and a
\* reference only to a live one (the barrier refuses a route to a root being retired).
\* The cell keeps the confirmed revision's content, so it runs a pass of the confirmed
\* revision after it gave up a candidate whose pass wrote a reused root (the fairness of
\* RewriteReused(dec.confirmed) in abandoned). The write is one step: the barrier ends a
\* pending attempt of the candidate before the next pass decides anything (ResolvePending).
RewriteReused(d) ==
  /\ Open /\ Writer /\ d # 0 /\ d \in {dec.confirmed, dec.candidate}
  /\ ~GConfirmedRewrite => core.desired = d
  /\ \E v \in SnapUnits(d) :
       /\ lw[v] # d /\ st[v] \in {"Preparing", "Retained"}
       /\ \A w \in {snap[d]["srv"]} \ {NoUnit} : st[w] \in {"Preparing", "Retained"}
       /\ lw' = [lw EXCEPT ![v] = d]
  /\ UNCHANGED <<auth, coreVars, decVars, st, retired, snap, urv, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

RootReady(u) ==
  /\ st[u] = "Preparing"
  /\ st' = [st EXCEPT ![u] = "Retained"]
  /\ UNCHANGED <<auth, coreVars, decVars, retired, snap, lw, urv, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

Takeover ==
  /\ On("leaders") /\ auth.gen = 1 /\ Open
  /\ auth' = [auth EXCEPT !.gen = 2, !.ver = @ + 1]
  \* The new generation collects the tombstones: a late write of an attempt of
  \* the old one is refused by its generation.
  /\ att' = [b \in Attempts |-> [att[b] EXCEPT !.tomb = FALSE]]
  /\ UNCHANGED <<coreVars, decVars, unitVars, cn, trafVars, scaleVars, pend, rsv, worldVars>>
  /\ Mon

\* The new generation writes only after every attempt of the old one ended.
GenReady ==
  /\ auth.applied < auth.gen
  /\ \A a \in pend : att[a].gen = auth.gen
  /\ auth' = [auth EXCEPT !.applied = auth.gen, !.ver = @ + 1]
  /\ UNCHANGED <<coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* Retirement: a leader decides on a read of the record, then writes the
\* decision by a conditional update of the same version.
\* Drained: no router installs the root and no request to it is in flight.
\* A roll forward commits before the routers install the candidate, so the
\* installed configurations must be drained too.
\* On the cell operator's path the probe of the RouteConverged condition
\* implements GDrainInstalled: before it retires the replaced instance, the
\* operator asks every router pod, for every host of the stable routes, until
\* each answers K times in a row from the instance the record serves
\* (operators/internal/releaseapply/routeprobe.go).
Drained(u) ==
  /\ u \notin Eff(CurCfg)
  /\ GDrainInstalled => u \notin Installed
  /\ GDrainInflight => u \notin InFlightUnits
  /\ u # cn.stable

Retirable(u) ==
  /\ st[u] \in {"Preparing", "Retained"}
  /\ GProtectedCheck => u \notin OperatorProtected
  /\ GRewriteFirst => Rewritten
  /\ Drained(u)
  /\ GNoIssuanceInFlight => ~Pending("secret", u)
  /\ ~Pending("unit", u) /\ ~Pending("update", u)
  /\ dec.phase \in {"idle", "abandoned"}

PlanRetire(l, u) ==
  /\ LeaderGen(l) = auth.gen /\ auth.applied = auth.gen /\ Open /\ plan[l].u = NoUnit
  /\ Retirable(u)
  /\ plan' = [plan EXCEPT ![l] = [ver |-> auth.ver, u |-> u]]
  /\ UNCHANGED <<auth, coreVars, dec, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

CommitRetire(l) ==
  /\ plan[l].u # NoUnit
  /\ LET u == plan[l].u IN
       IF /\ GDecisionVersion => plan[l].ver = auth.ver
          /\ st[u] \in {"Preparing", "Retained"}
         THEN /\ st' = [st EXCEPT ![u] = "Retiring"]
              /\ retired' = retired \cup {u}
              /\ auth' = [auth EXCEPT !.ver = @ + 1]
              /\ fl' = [fl EXCEPT !.stale = @ \/ LeaderGen(l) < auth.gen]
         ELSE UNCHANGED <<st, retired, auth, fl>>
  /\ plan' = [plan EXCEPT ![l] = [ver |-> 0, u |-> NoUnit]]
  /\ UNCHANGED <<coreVars, dec, snap, lw, urv, cn, trafVars, scaleVars, barVars, secret, ns, wk>>
  /\ Mon

\* DELETE with UID and resourceVersion preconditions, foreground: the root
\* terminates while the garbage collector removes its dependents.
DeleteRoot(u) ==
  /\ st[u] = "Retiring"
  /\ st' = [st EXCEPT ![u] = "Terminating"]
  /\ sc' = [sc EXCEPT ![u] = [@ EXCEPT !.chains = 0, !.rep = 0, !.kd = -1, !.hd = -1]]
  /\ UNCHANGED <<auth, coreVars, decVars, retired, snap, lw, urv, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

FinalizeRoot(u) ==
  /\ st[u] = "Terminating" /\ \A d \in Units : secret[d] # u
  /\ st' = [st EXCEPT ![u] = "Gone"]
  /\ UNCHANGED <<auth, coreVars, decVars, retired, snap, lw, urv, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

-----------------------------------------------------------------------------
\* Promotion of a revision: canary of the server (two Deployments, the
\* operator as the only writer of the weights), or, outside a canary, the
\* certification through the candidate's own instance. Public traffic moves to a
\* revision once the record confirms it (#1715).

\* Outside a canary the promotion starts with no change to any route; cn.phase
\* "full" marks it until the commit or the restore.
BeginPromotion ==
  /\ On("promote") /\ Open /\ Writer /\ dec.phase = "preparing"
  /\ LET d == dec.candidate IN
       /\ cn.phase = "idle"
       /\ dec' = [dec EXCEPT !.phase = "promoting"]
       /\ ~On("canary")
       \* Without the guard, the weights the code writes only in a canary reach this
       \* promotion: half of the traffic goes to the candidate before ACTIVE.
       /\ cn' = IF GCanaryOnlyWeights THEN [cn EXCEPT !.phase = "full"]
                ELSE [cn EXCEPT !.phase = "full", !.w = 1, !.pub = 1, !.from = SrvOf(dec.confirmed), !.to = SrvOf(d)]
       /\ UNCHANGED att
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, trafVars, scaleVars, pend, rsv, worldVars>>
  /\ Mon

\* The stable route follows the record: it moves to the confirmed revision once
\* the record names it, whatever revision the cell prepares next. Without
\* GStableAfterActive it moves to the candidate while the core has not decided it.
\* With "reroute" the move writes the IngressRoute of a new routes root and leaves the
\* old root's, which still leads to the server it replaces.
SwitchServers ==
  /\ On("promote") /\ Open /\ Writer /\ cn.w = 0 /\ cn.phase \in {"idle", "full"}
  /\ LET r == IF GStableAfterActive \/ dec.candidate = 0 THEN dec.confirmed ELSE dec.candidate
         to == SrvOf(r) IN
       /\ cn.stable # to
       \* No backend guard: the stable route moves only to the confirmed revision, whose
       \* certification needed its server Usable, so Retained (StablePathAvailable). The
       \* cell keeps the check that the backend is ready as a defense.
       /\ cn' = [cn EXCEPT !.stable = to,
                           !.stale = IF On("reroute") /\ cn.stale = NoUnit /\ cn.stable # to THEN cn.stable ELSE cn.stale]
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, decVars, plan, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

StartCanary ==
  /\ On("promote") /\ Open /\ Writer /\ dec.phase = "preparing"
  /\ LET d == dec.candidate IN
       /\ GBackendReady => \A c \in Comps : st[snap[d][c]] = "Retained"
       /\ cn.phase = "idle"
       /\ dec' = [dec EXCEPT !.phase = "promoting"]
       /\ On("canary")
       /\ cn' = [cn EXCEPT !.phase = IF On("b9") THEN "starting" ELSE "progress",
                           !.w = IF On("b9") THEN 0 ELSE cn.wNext + 1,
                           !.wNext = IF On("b9") THEN @ ELSE @ + 1, !.wrv = 1, !.pub = 0,
                           !.vstep = -1, !.vgen = cn.gen, !.frozen = -1,
                           !.ev = [stage |-> 0, w |-> 0, gen |-> 0, step |-> 0],
                           !.from = SrvOf(dec.confirmed), !.to = SrvOf(d),
                           !.stable = IF GStableRoute THEN @ ELSE NoUnit]
       /\ IF On("b9") THEN /\ FreeSlot # {} /\ Send("weighted", "op", NoUnit) ELSE UNCHANGED att
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, trafVars, scaleVars, pend, rsv, worldVars>>
  /\ Mon

\* Publish the next step (or, in recovery, the frozen one) as a patch
\* conditional on the weighted object's identity and resourceVersion.
PublishSend ==
  /\ Writer /\ cn.w # 0 /\ ~cn.patch.on
  /\ \/ /\ cn.phase = "progress" /\ cn.vstep < NSteps /\ cn.vstep >= 0
        /\ GPublishBeforeAdvance => (cn.pub = cn.vstep /\ cn.vgen = cn.gen)
        /\ cn' = [cn EXCEPT !.patch = [on |-> TRUE, w |-> cn.w, rv |-> cn.wrv, step |-> cn.vstep + 1]]
     \/ /\ cn.phase = "recovering" /\ cn.pub # cn.frozen /\ cn.frozen >= 0
        /\ cn' = [cn EXCEPT !.patch = [on |-> TRUE, w |-> cn.w, rv |-> cn.wrv, step |-> cn.frozen]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

PatchLand ==
  /\ cn.patch.on
  /\ cn' = [cn EXCEPT !.patch.on = FALSE,
                      !.pub = IF cn.w = cn.patch.w /\ cn.wrv = cn.patch.rv THEN cn.patch.step ELSE @,
                      !.wrv = IF cn.w = cn.patch.w /\ cn.wrv = cn.patch.rv THEN @ + 1 ELSE @]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* Another writer of the weights (absent from the design).
SecondWeightWriter ==
  /\ ~GSingleWeightWriter /\ cn.w # 0 /\ cn.pub < NSteps
  /\ cn' = [cn EXCEPT !.pub = @ + 1, !.wrv = @ + 1]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* Certification of the published step: endpoints, traffic on every router,
\* analysis of the AnalysisRun created for this step and generation.
VerifyEndpoints ==
  /\ cn.phase \in {"progress", "recovering"} /\ cn.w # 0 /\ cn.ev.stage = 0 /\ ~cn.patch.on
  /\ cn.phase = "recovering" => cn.pub = cn.frozen
  /\ ~(cn.vstep = cn.pub /\ cn.vgen = cn.gen)
  /\ \A u \in Eff(CurCfg) : Usable(u)
  /\ cn' = [cn EXCEPT !.ev = [stage |-> 1, w |-> cn.w, gen |-> cn.gen, step |-> cn.pub]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

VerifyTraffic ==
  /\ cn.ev.stage = 1
  /\ \A x \in Routers : rt[x] = CurCfg /\ CurCfg.w = cn.ev.w /\ CurCfg.step = cn.ev.step
  /\ cn' = [cn EXCEPT !.ev.stage = 2]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The AnalysisRun is a creation that can land late: through the barrier when
\* it is on, otherwise only while the environment is open. The mutant creates
\* it directly, whatever the phase.
StartAnalysis ==
  /\ On("analysis") /\ cn.ev.stage = 2
  /\ ~On("b9") \/ ~GAnalysisBarrier
  /\ GAnalysisBarrier => (Open /\ Writer)
  /\ cn' = [cn EXCEPT !.ev.stage = 3, !.arNext = @ + 1, !.old = cn.ar,
                      !.ar = [uid |-> cn.arNext + 1, gen |-> cn.ev.gen, step |-> cn.ev.step, w |-> cn.ev.w, done |-> FALSE]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

SendAnalysis ==
  /\ On("analysis") /\ On("b9") /\ GAnalysisBarrier /\ cn.ev.stage = 2 /\ Writer
  /\ ~Pending("analysis", NoUnit) /\ FreeSlot # {}
  /\ Send("analysis", "op", NoUnit)
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, cn, trafVars, scaleVars, worldVars>>
  /\ Mon

\* Storage of the AnalysisRun: only for the evidence still current.
StoreAnalysis(a) ==
  /\ Running(a) /\ att[a].kind = "analysis"
  /\ IF cn.ev.stage = 2 /\ cn.w # 0 /\ cn.ev.w = cn.w
       THEN /\ att' = [att EXCEPT ![a].st = "stored", ![a].rv = cn.arNext + 1]
            /\ cn' = [cn EXCEPT !.ev.stage = 3, !.arNext = @ + 1, !.old = cn.ar,
                                !.ar = [uid |-> cn.arNext + 1, gen |-> cn.ev.gen, step |-> cn.ev.step, w |-> cn.ev.w, done |-> FALSE]]
            /\ LateStore(a)
       ELSE /\ att' = [att EXCEPT ![a].st = "refused"]
            /\ UNCHANGED <<cn, fl>>
  /\ UNCHANGED <<auth, pend, rsv, coreVars, decVars, unitVars, trafVars, scaleVars, secret, ns, wk>>
  /\ Mon

\* The analysis controller writes a run's result; a run of an older step or
\* generation can still deliver after a loss. The operator reads the latest
\* result it sees.
DeliverAnalysis ==
  /\ \E run \in {cn.ar, cn.old} : run.uid # 0 /\ ~run.done
       /\ cn' = [cn EXCEPT !.res = [run EXCEPT !.done = TRUE],
                           !.ar.done = IF run.uid = cn.ar.uid THEN TRUE ELSE @,
                           !.old.done = IF run.uid = cn.old.uid THEN TRUE ELSE @]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The result is the current run's own: an older run delivering later changes
\* nothing. Without that binding (mutant) the operator reads the latest result
\* delivered, and an older one can block the current step for good.
AnalysisMatches ==
  IF ~On("analysis") THEN cn.ev.stage = 2
  ELSE /\ cn.ev.stage = 3
       /\ IF ~GAnalysisCurrent THEN cn.res.done
          ELSE IF GResultBound THEN cn.ar.done
          ELSE cn.res.done /\ cn.res.uid = cn.ar.uid
       /\ GAnalysisCurrent => (cn.ar.gen = cn.ev.gen /\ cn.ar.step = cn.ev.step /\ cn.ar.w = cn.ev.w)

CommitVerified ==
  /\ AnalysisMatches /\ cn.phase \in {"progress", "recovering"}
  /\ GInvalidateOnLoss => (cn.ev.w = cn.w /\ cn.ev.gen = cn.gen /\ cn.pub = cn.ev.step)
  /\ LET k == IF GAnalysisCurrent \/ ~On("analysis") THEN cn.ev.step ELSE cn.res.step IN
       cn' = [cn EXCEPT !.vstep = k, !.vgen = cn.gen,
                        !.ev = [stage |-> 0, w |-> 0, gen |-> 0, step |-> 0]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The weighted object disappears: the last certified step is frozen, the
\* recovery generation grows, older evidence is void. Before the first
\* certification the frozen step is the initial distribution, 100/0, which
\* the recovery certifies like any other.
Lose ==
  /\ On("loss") /\ cn.w # 0 /\ cn.losses < MaxLosses /\ cn.phase \in {"progress", "recovering"}
  /\ cn' = [cn EXCEPT !.w = 0, !.phase = "recovering", !.losses = @ + 1, !.gen = @ + 1,
                      !.frozen = IF cn.phase = "recovering" THEN @
                                 ELSE IF GRecoverInitial /\ cn.vstep < 0 THEN 0 ELSE cn.vstep,
                      !.ev = IF GInvalidateOnLoss THEN [stage |-> 0, w |-> 0, gen |-> 0, step |-> 0] ELSE @]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

Recreate ==
  /\ Writer /\ Open /\ cn.phase = "recovering" /\ cn.w = 0
  /\ IF On("b9")
       THEN /\ ~Pending("weighted", NoUnit) /\ FreeSlot # {} /\ Send("weighted", "op", NoUnit)
            /\ UNCHANGED cn
       ELSE /\ cn' = [cn EXCEPT !.w = cn.wNext + 1, !.wNext = @ + 1, !.wrv = 1, !.pub = 0]
            /\ UNCHANGED att
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, pend, rsv, worldVars>>
  /\ Mon

\* Resume after the exact recertification of the frozen step in the current
\* generation, on the published object.
Resume ==
  /\ cn.phase = "recovering" /\ cn.w # 0
  /\ GResumeExact => (cn.pub = cn.frozen /\ cn.vstep = cn.frozen /\ cn.vgen = cn.gen)
  /\ cn' = [cn EXCEPT !.phase = "progress"]
  /\ pz' = IF GIndependentPause THEN pz ELSE [pz EXCEPT !.req = FALSE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, sc, barVars, worldVars>>
  /\ Mon

\* At 100% certified the stable route moves to the candidate, then the
\* weighted object is dropped once every router installed that route.
SwitchStable ==
  /\ Writer /\ cn.phase = "progress" /\ cn.vstep = NSteps /\ cn.vgen = cn.gen /\ cn.pub = NSteps
  \* Once the record confirms the candidate (#1715): until then it serves through the
  \* weighted route only.
  /\ GStableAfterActive => cn.to = SrvOf(dec.confirmed)
  /\ cn' = [cn EXCEPT !.stable = cn.to, !.phase = "switching"]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The IngressRoute of the replaced routes root goes once the stable route moved, which
\* happens once the record confirms the revision (#1715), or once the revision is decided. With GStaleRouteFirst it goes right after
\* the pass that wrote the new one, with no wait for any router: a router installs each
\* provider snapshot whole (one rt[x] per step), so it goes from the old route to the new one
\* and never to none. The kind test of the route swap under traffic checks that premise on
\* Traefik. Without the guard, the order of a retirement: the routes root goes with the
\* instance it leads to, once no router serves that instance, and a router that holds both
\* routes keeps serving the old one, so the instance is never drained.
DeleteStaleRoute ==
  /\ On("reroute") /\ Open /\ Writer /\ cn.stale # NoUnit
  /\ dec.phase \in {"promoting", "idle", "abandoned"} \/ (dec.phase = "compensating" /\ cn.phase = "idle")
  /\ ~GStaleRouteFirst => cn.stale \notin Installed
  /\ cn' = [cn EXCEPT !.stale = NoUnit]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

DropWeighted ==
  /\ cn.phase = "switching" /\ \A x \in Routers : rt[x].stable = cn.stable
  /\ cn' = [cn EXCEPT !.w = 0, !.phase = "idle", !.from = NoUnit, !.to = NoUnit, !.ar = NoRun, !.old = NoRun, !.res = NoRun]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The worker switches to the candidate during its promotion. The cell operator
\* runs a prepared candidate's worker at once (releaseapply has no switch), so
\* the worker takes work before ACTIVE: #1715 records the gap, and the model
\* follows the code until a switch after the confirmation exists there.
SwitchWorker ==
  /\ dec.phase = "promoting"
  /\ wk.active # WrkOf(dec.candidate)
  /\ wk' = [wk EXCEPT !.active = WrkOf(dec.candidate)]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, fl>>
  /\ Mon

WorkerFail ==
  /\ On("worker") /\ dec.candidate # 0 /\ Healthy(WrkOf(dec.candidate))
  /\ WrkOf(dec.candidate) \notin wk.failed
  /\ wk' = [wk EXCEPT !.bad = @ \cup {WrkOf(dec.candidate)}, !.failed = @ \cup {WrkOf(dec.candidate)}]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, fl>>
  /\ Mon

WorkerHeal(u) ==
  /\ Feasible /\ u \in wk.bad
  /\ wk' = [wk EXCEPT !.bad = @ \ {u}]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, fl>>
  /\ Mon

-----------------------------------------------------------------------------
\* Activation, compensation and reconciliation in the cell.

\* The cell learns the answer, or asks again after losing it.
LearnAnswer ==
  /\ core.answer \in {"confirmed", "rejected"} /\ dec.known = "none" /\ dec.candidate # 0
  /\ core.cert.rev = dec.candidate
  /\ dec' = [dec EXCEPT !.known = core.answer]
  /\ UNCHANGED <<auth, core, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The cell asks the core how its candidate's operation ended, at any time, as
\* the agent does on every report (StatusVersions with the candidate): only a
\* terminal answers. The operation active confirms the candidate; failed,
\* compensated or superseded ends it ("ended"). In flight, the cell asks again
\* later. A rejected certification is no terminal: the operation goes on, and
\* the cell keeps asking. Reading the ACTIVE pointer instead takes an operation
\* still in flight for a rejection (GRequeryOutcome = FALSE), and the core may
\* then activate a candidate the cell gave up.
Requery ==
  /\ GRequery /\ dec.known \in {"none", "rejected"} /\ dec.candidate # 0
  /\ IF GRequeryOutcome
       THEN /\ core.terminal[dec.candidate] # "none"
            /\ dec' = [dec EXCEPT !.known = IF core.terminal[dec.candidate] = "active" THEN "confirmed" ELSE "ended"]
       ELSE dec' = [dec EXCEPT !.known = IF core.active = dec.candidate THEN "confirmed" ELSE "ended"]
  /\ UNCHANGED <<auth, core, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* A local failure during promotion: the decision is persisted, then the
\* confirmed Deployment takes the stable route back and the worker returns.
DetectFailure ==
  /\ Open /\ dec.phase = "promoting" /\ ~Healthy(WrkOf(dec.candidate)) /\ dec.known # "confirmed"
  /\ dec' = [dec EXCEPT !.phase = "compensating"]
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The core ended the candidate's operation without activating it: the cell
\* compensates, as for a local failure.
CompensateEnded ==
  /\ Open /\ dec.phase \in {"preparing", "promoting"} /\ dec.known = "ended"
  /\ dec' = [dec EXCEPT !.phase = "compensating"]
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

Restore ==
  /\ GRestore /\ Writer /\ dec.phase = "compensating"
  /\ cn' = [cn EXCEPT !.stable = SrvOf(dec.confirmed), !.w = 0, !.phase = "idle", !.patch.on = FALSE,
                      !.ar = NoRun, !.old = NoRun, !.res = NoRun,
                      !.stale = StaleAfter(SrvOf(dec.confirmed))]
  /\ wk' = [wk EXCEPT !.active = IF GRestoreWorker THEN WrkOf(dec.confirmed) ELSE @]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, secret, ns, fl>>
  /\ Mon

RestoreDone ==
  /\ dec.phase = "compensating" /\ cn.phase = "idle" /\ cn.stable = SrvOf(dec.confirmed)
  \* No wait for the candidate's IngressRoute: the stable route moves to a revision only
  \* once the record confirms it (SwitchServers, SwitchStable), so a compensation never
  \* has one to take back (CompensationRestoresContent). The cell keeps the wait for the
  \* route in its restore as a defense.
  /\ \A x \in Routers : rt[x] = CurCfg
  /\ dec' = [dec EXCEPT !.phase = "compensated"]
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* Both snapshots stay until the outcome is known; a rejection, or no
\* certification sent, abandons the candidate by a persisted decision. It
\* waits for the restore: once the candidate is dropped, no step knows that
\* what it wrote on a root it shares with the confirmed revision is its own
\* (releaseapply.Applier.Abandon).
Abandon ==
  /\ \/ dec.phase = "compensated"
     \/ ~GAbandonAfterRestore /\ dec.phase = "compensating"
  /\ dec.known # "confirmed"
  /\ GPreserveBoth => (dec.known \in {"rejected", "ended"} \/ core.cert.rev # dec.candidate)
  /\ dec' = [dec EXCEPT !.candidate = 0, !.phase = "abandoned", !.known = "none", !.ab = dec.candidate]
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* Without a requery, a lost answer is taken as a rejection (mutant).
AbandonOnLost ==
  /\ ~GRequery /\ dec.phase = "compensated" /\ core.answer = "lost" /\ dec.known = "none"
  /\ dec' = [dec EXCEPT !.candidate = 0, !.phase = "abandoned", !.known = "none", !.ab = dec.candidate]
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* The core confirmed a candidate the cell had restored away from: the cell
\* rolls forward to it, then commits.
RollForward ==
  /\ Writer /\ dec.phase = "compensated" /\ dec.known = "confirmed"
  /\ wk' = [wk EXCEPT !.active = WrkOf(dec.candidate)]
  /\ dec' = [dec EXCEPT !.phase = "promoting"]
  /\ UNCHANGED <<auth, core, plan, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, fl>>
  /\ Mon

\* The confirmation writes the candidate's values on a worker root it reuses from
\* the candidate's own copy, in the step that names it confirmed
\* (releaseapply.Applier.Confirm writes them before the record). Once the record
\* names it, no later step of the revision writes them. The candidate's pass writes
\* them first, and the restore of an abandoned candidate takes them back
\* (DependentDelete.tla); this module leaves both steps out.
CommitActivation ==
  /\ Open /\ dec.phase = "promoting" /\ dec.known = "confirmed"
  /\ wk.active = WrkOf(dec.candidate)
  \* A deferred object another owner holds refuses the write (ErrConfirmRefused): the
  \* candidate stalls until the owner lets it go, never abandoned once activated.
  /\ GConfirmRefused => ~fl.dconf
  /\ dec' = [confirmed |-> dec.candidate, candidate |-> 0, phase |-> "idle", known |-> "none", ab |-> 0]
  \* A canary keeps its weighted route at the last step until the stable route moves.
  /\ cn' = IF cn.w # 0 THEN cn ELSE [cn EXCEPT !.phase = "idle", !.from = NoUnit, !.to = NoUnit]
  /\ wk' = IF GConfirmDeferred THEN [wk EXCEPT !.vals[WrkOf(dec.candidate)] = dec.candidate] ELSE wk
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, trafVars, scaleVars, barVars, secret, ns, fl>>
  /\ Mon

\* The certification pass finds the deferred write refused (Applier.DeferredRefusal) and
\* writes Ready False with reason DeferredWriteRefused: the core sees why the candidate
\* is not certified. Each pass writes it again while the refusal lasts. It is a status
\* write like CertifySend's, so it waits for the one in flight (~Pending).
ReportHeld ==
  /\ GReportHeld
  /\ Open /\ dec.phase = "promoting" /\ CandidateServes /\ fl.dconf /\ ~core.held
  /\ ~Pending("status", <<dec.candidate, "srv">>)
  /\ core' = [core EXCEPT !.held = TRUE]
  /\ UNCHANGED <<auth, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

\* Another owner takes an object the candidate defers on the root it shares with the
\* confirmed revision while the candidate is in flight, perhaps after its certification was
\* decided (dlate: stored, or a status write that certifies it still in flight): the race
\* the certification cannot see. Once per candidate.
DeferredConflictAppears ==
  /\ On("held") /\ On("heldlate") /\ Open /\ dec.candidate # 0 /\ dec.phase \in {"preparing", "promoting"}
  /\ WrkOf(dec.candidate) = WrkOf(dec.confirmed) /\ ~fl.dconf /\ ~fl.dseen
  /\ fl' = [fl EXCEPT !.dconf = TRUE, !.dseen = TRUE,
                       !.dlate = \/ core.cert.on /\ core.cert.rev = dec.candidate
                                 \/ Pending("status", <<dec.candidate, "srv">>)]
  /\ UNCHANGED <<auth, core, plan, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, wk>>
  /\ Mon

\* The other owner lets go of the object the candidate defers.
ReleaseDeferredConflict ==
  /\ fl.dconf
  /\ fl' = [fl EXCEPT !.dconf = FALSE]
  /\ UNCHANGED <<auth, core, plan, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, wk>>
  /\ Mon

\* A candidate superseded by a newer intent before certification is abandoned.
Supersede ==
  /\ Open /\ dec.candidate # 0 /\ core.desired > dec.candidate /\ core.delivered > dec.candidate
  /\ dec.phase \in {"preparing", "promoting"} /\ dec.known # "confirmed"
  /\ core.active # dec.candidate
  /\ dec' = [dec EXCEPT !.phase = "compensating"]
  /\ auth' = [auth EXCEPT !.ver = @ + 1]
  /\ UNCHANGED <<core, plan, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

-----------------------------------------------------------------------------
\* Traffic: two routers install the configuration with their own delay.

\* With "routers" each router installs on its own; otherwise both together.
Propagate(x) ==
  /\ rt[x] # CurCfg
  /\ rt' = IF On("routers") THEN [rt EXCEPT ![x] = CurCfg] ELSE [y \in Routers |-> CurCfg]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, inflight, scaleVars, barVars, worldVars>>
  /\ Mon

Forward(x, u) ==
  /\ On("traffic") /\ u \in Eff(rt[x]) /\ ns.app = "Active" /\ ~\E q \in inflight : q[1] = x /\ q[2] = u
  /\ inflight' = inflight \cup {<<x, u, sc[u].ir[x]>>}
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, rt, scaleVars, barVars, worldVars>>
  /\ Mon

Answer(x, u) ==
  /\ \E q \in inflight : q[1] = x /\ q[2] = u /\ inflight' = inflight \ {q}
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, rt, scaleVars, barVars, worldVars>>
  /\ Mon

-----------------------------------------------------------------------------
\* Scale: one ScaledObject per workload; KEDA and the HPA it derives are the
\* two writers of one chain, each deciding on what it observed and writing
\* later. Only the server roots are scaled in the model.

ScaleUnit(u) == On("scale") /\ u[2] = "srv" /\ st[u] \in {"Preparing", "Retained"}
InBudget(u) == sc[u].srv < ScaleBudget /\ sc[u].gen < ScaleBudget
MinOf(m) == IF m = "manual" THEN 2 ELSE IF m = "hpa" THEN 1 ELSE 0
\* The floor of a mode while the interceptor does not route: HTTP at zero
\* keeps one replica until the interceptor is proven.
FloorOf(m) == IF m = "http0" THEN 1 ELSE MinOf(m)
\* The minimum the operator configures in the ScaledObject: under HTTP at
\* zero, 1 until the route is on the interceptor (GMinAfterRoute), which it
\* reaches only once the interceptor routes the host (GRouteAfterTable).
\* min0: the operator wrote minimum 0 in the ScaledObject (Doze); until then,
\* and again after Wake, HTTP at zero keeps the minimum at 1. The route and
\* the minimum are two writes on two objects, so each guard orders them.
MinCfg(u) == IF sc[u].mode = "http0" /\ ~sc[u].min0 THEN 1 ELSE MinOf(sc[u].mode)
Min2(a, b) == IF a < b THEN a ELSE b
\* Pause and resume are new configurations of every chain; a chain observed
\* its configuration when no write decided under an older one is on its way.
NewScaleGen == [u \in Units |-> IF u[2] = "srv" THEN [sc[u] EXCEPT !.gen = @ + 1] ELSE sc[u]]
\* The operator does not see the writes in flight. It ends the attempts decided
\* under an older configuration with a conditional write on the workload
\* (GScaleObserved): an attempt admitted earlier carries an older
\* resourceVersion and conflicts; its retry meets the admission under the
\* current bounds.
Fence(x) == IF GScaleObserved THEN [x EXCEPT !.srv = @ + 1] ELSE x


\* A mode change is a new configuration of the chain; lowering the floor is
\* the operator's decision and goes with it, raising it waits (RaiseFloor).
SetMode(u, m) ==
  /\ ScaleUnit(u) /\ Open /\ sc[u].mode # m /\ InBudget(u)
  /\ sc' = [sc EXCEPT ![u] = [@ EXCEPT !.mode = m, !.gen = @ + 1, !.floor = Min2(@, FloorOf(m)),
              !.min0 = FALSE, !.fs = sc[u].fs /\ ~GFenceFresh, !.chains = IF GSingleChain THEN (IF GCanonicalChain THEN @ ELSE 0) ELSE 2]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* Without a canonical chain, the replaced controller comes back later.
RecreateChain(u) ==
  /\ ~GCanonicalChain /\ ScaleUnit(u) /\ sc[u].chains = 0
  /\ sc' = [sc EXCEPT ![u].chains = 1]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

Retarget(u, v) ==
  /\ ~GChainTarget /\ ScaleUnit(u) /\ v # u /\ st[v] = "Retained" /\ v[2] = "srv"
  /\ sc' = [sc EXCEPT ![u].target = v]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* The floor rises to the mode's once the capacity is there and no write
\* decided under an older configuration is still on its way.
RaiseFloor(u) ==
  /\ ScaleUnit(u) /\ sc[u].floor < FloorOf(sc[u].mode)
  /\ GScaleOrder => sc[u].rep >= FloorOf(sc[u].mode)
  /\ sc' = [sc EXCEPT ![u] = Fence([@ EXCEPT !.floor = FloorOf(sc[u].mode)])]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

Idle(u) == u \notin InFlightUnits

\* KEDA: zero when paused, or under HTTP at zero when idle with the
\* interceptor's routing proven; the minimum when waking from zero.
KedaDecide(u) ==
  /\ ScaleUnit(u) /\ sc[u].kd = -1 /\ InBudget(u)
  /\ \/ /\ pz.eff /\ sc[u].rep > 0
        /\ sc' = [sc EXCEPT ![u].kd = 0, ![u].kdv = sc[u].srv]
     \/ /\ ~pz.eff /\ sc[u].mode = "http0" /\ Idle(u) /\ sc[u].rep > 0
        /\ MinCfg(u) = 0
        /\ sc' = [sc EXCEPT ![u].kd = 0, ![u].kdv = sc[u].srv]
     \* Below the minimum it restores the minimum, load or not (KEDA 2.16 scales
     \* an inactive workload to minReplicaCount); at zero under HTTP at zero a
     \* request the interceptor holds activates the trigger and wakes it.
     \/ /\ ~pz.eff /\ sc[u].rep < MinCfg(u)
        /\ sc' = [sc EXCEPT ![u].kd = MinCfg(u), ![u].kdv = sc[u].srv]
     \/ /\ ~pz.eff /\ sc[u].mode = "http0" /\ sc[u].rep = 0 /\ MinCfg(u) = 0 /\ ~Idle(u)
        /\ sc' = [sc EXCEPT ![u].kd = 1, ![u].kdv = sc[u].srv]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* The HPA computes the load's demand within the mode's limits.
HpaDecide(u, n) ==
  /\ ScaleUnit(u) /\ sc[u].hd = -1 /\ InBudget(u) /\ ~pz.eff /\ sc[u].rep > 0
  /\ n # sc[u].rep /\ n >= MinCfg(u)
  /\ sc' = [sc EXCEPT ![u].hd = n, ![u].hdv = sc[u].srv]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* A write of /scale is an attempt the admission sees and the API server then
\* stores. Each attempt carries a resourceVersion and is stored only on it
\* (GAttemptRV): KEDA reads the scale right before its write, so its attempt
\* carries the current version, and on a conflict it gives up; the HPA's first
\* attempt carries the version its decision read, and on a conflict it reads
\* the scale again and retries with the same decision (RetryOnConflict in the
\* HPA controller). The resourceVersion orders an attempt after every write it
\* read, and does not bind the decision to the read it was made on: a decision
\* made before the pause can be stored after it. The admission refuses an
\* autoscaler's write off the paused count while the ScaledObject is paused
\* (GScaleAdmit); a refused attempt drops the decision.
CanLand(u, v) == Live(st[u]) /\ st[u] # "Terminating" /\ sc[u].dep # "absent"
\* A ScaledObject being deleted no longer pauses (sod): its pause ends there.
PausedFor(u) == pz.eff /\ ~sc[u].sod
\* One rule for every writer of the replicas: within the bounds of the
\* canonical ScaledObject (MinCfg), 0..0 while it is paused.
Lo(u) == IF PausedFor(u) \/ ~GScaleBounds THEN 0 ELSE MinCfg(u)
Hi(u) == IF PausedFor(u) THEN 0 ELSE 2
Refused(u, n) == GScaleAdmit /\ (n < Lo(u) \/ n > Hi(u))
Stores(u, rv) == ~GAttemptRV \/ rv = sc[u].srv

KedaAdmit(u) ==
  /\ sc[u].kd # -1 /\ sc[u].ka = -1
  /\ sc' = [sc EXCEPT ![u] = IF Refused(u, sc[u].kd) THEN [@ EXCEPT !.kd = -1] ELSE [@ EXCEPT !.ka = sc[u].srv]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

KedaLand(u) ==
  /\ sc[u].ka # -1
  /\ sc' = [sc EXCEPT ![u] = IF Stores(u, sc[u].ka) /\ CanLand(u, sc[u].kdv)
                               THEN [@ EXCEPT !.rep = sc[u].kd, !.srv = @ + 1, !.kd = -1, !.ka = -1]
                               ELSE [@ EXCEPT !.kd = -1, !.ka = -1]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

HpaAdmit(u) ==
  /\ sc[u].hd # -1 /\ sc[u].ha = -1
  /\ sc' = [sc EXCEPT ![u] = IF Refused(u, sc[u].hd) THEN [@ EXCEPT !.hd = -1, !.hr = FALSE]
                               ELSE [@ EXCEPT !.ha = IF sc[u].hr THEN sc[u].srv ELSE sc[u].hdv]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

HpaLand(u) ==
  /\ sc[u].ha # -1
  /\ sc' = [sc EXCEPT ![u] = IF Stores(u, sc[u].ha)
                               THEN IF CanLand(u, sc[u].hdv)
                                      THEN [@ EXCEPT !.rep = sc[u].hd, !.srv = @ + 1, !.hd = -1, !.ha = -1, !.hr = FALSE]
                                      ELSE [@ EXCEPT !.hd = -1, !.ha = -1, !.hr = FALSE]
                               ELSE [@ EXCEPT !.ha = -1, !.hr = TRUE]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* The operator writes the replicas only through the same admission: it
\* raises a workload to the floor of the mode it read, with a write conditional
\* on its read of the workload (barrier.Writer.Update needs the
\* resourceVersion). The write can land after a mode change or a pause it did
\* not see; a conflict sends it back to read again, so it is not retried with
\* the same decision. The model bounds one such write per workload.
OpDecide(u) ==
  /\ On("opwrite") /\ ScaleUnit(u) /\ sc[u].od = -1 /\ ~sc[u].ou /\ InBudget(u)
  /\ sc[u].rep < FloorOf(sc[u].mode)
  /\ sc' = [sc EXCEPT ![u].od = FloorOf(sc[u].mode), ![u].odv = sc[u].srv, ![u].ou = TRUE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

OpAdmit(u) ==
  /\ sc[u].od # -1 /\ sc[u].oa = -1
  /\ sc' = [sc EXCEPT ![u] = IF GNoWriterExemption /\ Refused(u, sc[u].od) THEN [@ EXCEPT !.od = -1]
                               ELSE [@ EXCEPT !.oa = sc[u].odv]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

OpLand(u) ==
  /\ sc[u].oa # -1
  /\ sc' = [sc EXCEPT ![u] = IF Stores(u, sc[u].oa) /\ CanLand(u, sc[u].odv)
                               THEN [@ EXCEPT !.rep = sc[u].od, !.srv = @ + 1, !.od = -1, !.oa = -1]
                               ELSE [@ EXCEPT !.od = -1, !.oa = -1]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* Entering HTTP at zero: the InterceptorRoute is applied, the interceptor is
\* proven to route the host, the route moves to the interceptor, and only then
\* the minimum drops to zero (MinCfg).
ApplyInterceptorRoute(u) ==
  /\ ScaleUnit(u) /\ sc[u].mode = "http0" /\ ~sc[u].iroute
  /\ sc' = [sc EXCEPT ![u].iroute = TRUE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* Environment: an InterceptorRoute never creates a ScaledObject in add-on
\* 0.16.1 (operator/controllers/http/interceptorroute_controller.go only
\* writes its status), but an HTTPScaledObject still does, unless annotated
\* (operator/controllers/http/app.go). Anyone who could write one for
\* the workload would add a second chain at any moment, whatever the mode; the
\* admission policy loop-runtime-no-httpscaledobjects refuses every write.
AddonScaledObject(u) ==
  /\ ~GNoHttpScaledObject /\ ScaleUnit(u) /\ sc[u].chains = 1
  /\ sc' = [sc EXCEPT ![u].chains = 2]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

ProveInterceptor(u) ==
  /\ ScaleUnit(u) /\ sc[u].mode = "http0" /\ sc[u].iroute /\ ~sc[u].tbl
  /\ sc' = [sc EXCEPT ![u].tbl = TRUE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

RouteToInterceptor(u) ==
  /\ ScaleUnit(u) /\ sc[u].mode = "http0" /\ sc[u].route = "svc" /\ sc[u].iroute /\ InBudget(u)
  /\ GRouteAfterTable => sc[u].tbl
  /\ sc' = [sc EXCEPT ![u].route = "icpt"]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* Traefik installs the IngressRoute the operator wrote on its own time, router
\* by router with "routers".
InstallRoute(x, u) ==
  /\ ScaleUnit(u) /\ sc[u].ir[x] # sc[u].route
  /\ sc' = [sc EXCEPT ![u].ir = IF On("routers") THEN [@ EXCEPT ![x] = sc[u].route]
                                 ELSE [y \in Routers |-> sc[u].route]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* Inside HTTP at zero the route alternates, as Knative's activator leaves the
\* path: an app with load wakes (the minimum goes back to 1), the route moves
\* to the Service once the floor is certified, and it moves back to the
\* interceptor (RouteToInterceptor) before the app may doze (the minimum drops
\* to 0). When the operator does it is free in the model: safety holds under
\* any sequence, and the hysteresis only bounds how often (RouteHysteresis).
\* ScaleBudget bounds the switches to keep the state space finite and decides
\* nothing. Mechanism
\* "alternate"; without it the route stays on the interceptor until the mode
\* changes.
AltUnit(u) == On("alternate") /\ ScaleUnit(u)
Wake(u) ==
  /\ AltUnit(u) /\ sc[u].mode = "http0" /\ sc[u].min0 /\ InBudget(u)
  /\ sc' = [sc EXCEPT ![u] = [@ EXCEPT !.min0 = FALSE, !.gen = @ + 1]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

Doze(u) ==
  /\ ScaleUnit(u) /\ sc[u].mode = "http0" /\ ~sc[u].min0 /\ InBudget(u)
  /\ GMinAfterRoute => sc[u].route = "icpt" /\ OnInterceptor(u)
  /\ sc' = [sc EXCEPT ![u] = [@ EXCEPT !.min0 = TRUE, !.fs = sc[u].fs /\ ~GFenceFresh, !.gen = @ + 1]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* The route goes back to the Service in two writes on two objects: first the
\* conditional write on the workload that ends every write decided under an
\* older configuration (fs), then the IngressRoute. Leaving HTTP at zero, and
\* inside it once the app is awake. A Doze or a mode change in between clears
\* fs, so the route waits for a new fence. Only after leaving, with every
\* router on the Service and no request left in the interceptor, does the
\* InterceptorRoute go: deleting it drops its queue counter
\* (pkg/routing/table.go, RemoveKey).
FenceForService(u) ==
  /\ ScaleUnit(u) /\ sc[u].route = "icpt" /\ ~sc[u].fs /\ sc[u].rep >= sc[u].floor /\ InBudget(u)
  /\ sc[u].mode = "http0" => On("alternate") /\ sc[u].floor >= 1 /\ (GWakeFirst => ~sc[u].min0)
  /\ sc' = [sc EXCEPT ![u] = Fence([@ EXCEPT !.fs = TRUE])]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

RouteToService(u) ==
  /\ ScaleUnit(u) /\ sc[u].route = "icpt" /\ sc[u].fs /\ InBudget(u)
  \* The fence ended older writes; a pause can still take the replicas down
  \* after it, so the capacity is read again right before the route moves.
  /\ sc[u].rep >= sc[u].floor
  /\ sc' = [sc EXCEPT ![u] = [@ EXCEPT !.route = "svc", !.fs = FALSE]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

DropInterceptorRoute(u) ==
  /\ ScaleUnit(u) /\ sc[u].mode # "http0" /\ sc[u].iroute
  /\ GDropAfterRoute => sc[u].route = "svc" /\ OnService(u) /\ ~\E q \in inflight : q[2] = u /\ q[3] = "icpt"
  /\ sc' = [sc EXCEPT ![u].iroute = FALSE, ![u].tbl = FALSE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* Pause: a request is queued while a promotion runs and becomes a pause
\* revision after the terminal transition; recovery never consumes it.
RequestPause ==
  /\ On("pause") /\ ~pz.req /\ ~pz.eff /\ ~pz.resuming
  /\ \A u \in Units : u[2] = "srv" => sc[u].gen + 2 <= ScaleBudget
  /\ pz' = [pz EXCEPT !.req = TRUE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, sc, barVars, worldVars>>
  /\ Mon

ApplyPause ==
  /\ pz.req /\ Open
  /\ GQueuePause => (dec.phase = "idle" /\ dec.candidate = 0)
  /\ pz' = [req |-> FALSE, eff |-> TRUE, cert |-> FALSE, resuming |-> FALSE]
  /\ sc' = NewScaleGen
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, barVars, worldVars>>
  /\ Mon

\* The operator sees the workloads, not the autoscalers' decisions in flight.
\* It certifies on zero replicas observed, with a conditional write on that
\* read (GPauseDrain): an attempt admitted before the pause carries an older
\* resourceVersion, conflicts, and is admitted again under the pause.
CertifyPause ==
  /\ pz.eff /\ ~pz.cert
  /\ \A u \in Units : (u[2] = "srv" /\ Live(st[u])) => sc[u].rep = 0 /\ sc[u].dep # "absent"
  /\ pz' = [pz EXCEPT !.cert = TRUE]
  /\ sc' = IF GPauseDrain
            THEN [u \in Units |-> IF u[2] = "srv" /\ Live(st[u]) /\ sc[u].dep # "absent" THEN [sc[u] EXCEPT !.srv = @ + 1] ELSE sc[u]]
            ELSE sc
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, barVars, worldVars>>
  /\ Mon

\* The Deployment object of a workload, apart from the operator's lifecycle of
\* its root (mechanism "objects"). A create carries no resourceVersion: one
\* admitted before the pause is stored whenever the name is free, so the guard
\* keeps the name taken during the pause. The deletion has three paths: by
\* name, by collection (the request names no object; the guard reads it from
\* the old object), and an update that removes the last finalizer of an
\* object deleted earlier. The model bounds one create per workload.
ObjUnit(u) == On("objects") /\ ScaleUnit(u)
DeleteRefused(guard, u) == guard /\ PausedFor(u)

CreateAdmit(u, n) ==
  /\ ObjUnit(u) /\ ~sc[u].cu
  /\ sc' = [sc EXCEPT ![u] = [@ EXCEPT !.cu = TRUE, !.cr = IF Refused(u, n) THEN -1 ELSE n]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* The API server stores the create only when the name is free.
CreateLand(u) ==
  /\ sc[u].cr # -1
  /\ sc' = [sc EXCEPT ![u] = IF sc[u].dep = "absent"
                               THEN [@ EXCEPT !.dep = "present", !.rep = sc[u].cr, !.srv = @ + 1, !.cr = -1]
                               ELSE [@ EXCEPT !.cr = -1]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* A deletion by name or by collection; with a finalizer the object stays,
\* being deleted, until the update that removes it.
DeleteObject(u, byName, finalizer) ==
  /\ ObjUnit(u) /\ sc[u].dep = "present"
  /\ ~DeleteRefused(IF byName THEN GDeleteAdmit ELSE GDeleteCollection, u)
  /\ sc' = [sc EXCEPT ![u] = IF finalizer THEN [@ EXCEPT !.dep = "deleting"]
                               ELSE [@ EXCEPT !.dep = "absent", !.rep = 0, !.srv = @ + 1]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

RemoveLastFinalizer(u) ==
  /\ sc[u].dep = "deleting" /\ ~DeleteRefused(GLastFinalizer, u)
  /\ sc' = [sc EXCEPT ![u] = [@ EXCEPT !.dep = "absent", !.rep = 0, !.srv = @ + 1]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

\* The deletion of the ScaledObject ends the pause of its workload, so the
\* garbage collector may delete a Deployment the ScaledObject owns.
DeleteScaledObject(u) ==
  /\ ObjUnit(u) /\ ~sc[u].sod
  /\ sc' = [sc EXCEPT ![u].sod = TRUE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, pz, barVars, worldVars>>
  /\ Mon

Unpause ==
  /\ On("pause") /\ pz.eff
  /\ pz' = [pz EXCEPT !.eff = FALSE, !.cert = FALSE, !.resuming = TRUE]
  /\ sc' = NewScaleGen
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, barVars, worldVars>>
  /\ Mon

\* The resumed workloads are back in traffic once their capacity is back.
ResumeDone ==
  /\ pz.resuming
  /\ \A u \in Units : (u[2] = "srv" /\ st[u] = "Retained") => sc[u].rep >= Required(u)
  /\ pz' = [pz EXCEPT !.resuming = FALSE]
  /\ sc' = [u \in Units |-> IF u[2] = "srv" /\ st[u] = "Retained" THEN Fence(sc[u]) ELSE sc[u]]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, barVars, worldVars>>
  /\ Mon

-----------------------------------------------------------------------------
\* Deletion of the environment: closing, drain of every pending write, the
\* application namespace (listing, deletion, finalization), the execution
\* namespace, verified absence, the tomb, the acknowledgement.

NoEv == [stage |-> 0, w |-> 0, gen |-> 0, step |-> 0]

\* Closing voids the canary evidence in progress, so no AnalysisRun can be
\* created from it afterwards (GAnalysisBarrier also covers that creation's
\* path; the mutant drops both halves).
Close ==
  /\ core.deleting /\ Open
  /\ auth' = [auth EXCEPT !.phase = "Closing", !.ver = @ + 1]
  /\ cn' = IF GAnalysisBarrier THEN [cn EXCEPT !.ev = NoEv] ELSE cn
  /\ UNCHANGED <<coreVars, decVars, unitVars, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

Drain ==
  /\ auth.phase = "Closing" /\ ~rsv.on
  /\ GDrainPending => pend = {}
  /\ auth' = [auth EXCEPT !.phase = "Drained", !.ver = @ + 1]
  /\ UNCHANGED <<coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, worldVars>>
  /\ Mon

DeleteAppNs ==
  /\ auth.phase = "Drained" /\ ns.app = "Active"
  /\ ns' = [ns EXCEPT !.app = "Terminating"]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, wk, fl>>
  /\ Mon

\* The namespace controller lists what it finds; a listing can miss an object.
Listings == {AppObjects} \cup {AppObjects \ {o} : o \in AppObjects}
ListApp(S) ==
  /\ ns.app = "Terminating" /\ S \in Listings /\ S # {}
  /\ ns' = [ns EXCEPT !.listed = S]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, wk, fl>>
  /\ Mon

DeleteListed ==
  /\ ns.app = "Terminating" /\ ns.listed # {}
  /\ LET L == ns.listed IN
       /\ st' = [u \in Units |-> IF <<"unit", u>> \in L THEN "Gone" ELSE st[u]]
       /\ sc' = [u \in Units |-> IF <<"unit", u>> \in L THEN [sc[u] EXCEPT !.chains = 0, !.rep = 0] ELSE sc[u]]
       /\ secret' = [d \in Units |-> IF <<"secret", d>> \in L THEN NoUnit ELSE secret[d]]
       /\ cn' = IF <<"weighted", NoUnit>> \in L THEN [cn EXCEPT !.w = 0, !.ev = IF GAnalysisBarrier THEN NoEv ELSE @] ELSE cn
       /\ fl' = [fl EXCEPT !.foreign = @ /\ <<"foreign", NoUnit>> \notin L,
                           !.foreignHit = @ \/ <<"foreign", NoUnit>> \in L]
       /\ ns' = [ns EXCEPT !.listed = {}]
  /\ UNCHANGED <<auth, coreVars, decVars, retired, snap, lw, urv, trafVars, pz, barVars, wk>>
  /\ Mon

\* Finalization follows a listing that found the namespace empty; without
\* that check (mutant) it follows any deletion of listed objects.
FinalizeApp ==
  /\ ns.app = "Terminating" /\ ns.listed = {}
  /\ GVerifyAbsence => AppObjects = {}
  /\ ns' = [ns EXCEPT !.app = "Gone"]
  /\ inflight' = {}
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, rt, scaleVars, barVars, secret, wk, fl>>
  /\ Mon

DeleteExecNs ==
  /\ ns.app = "Gone" /\ ns.exec = "Active"
  /\ ns' = [ns EXCEPT !.exec = "Gone"]
  /\ cn' = [cn EXCEPT !.ar = NoRun, !.old = NoRun, !.res = NoRun]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, trafVars, scaleVars, barVars, secret, wk, fl>>
  /\ Mon

VerifyAbsence ==
  /\ auth.phase = "Drained" /\ ns.app = "Gone" /\ ns.exec = "Gone" /\ ~ns.verified
  /\ GVerifyAbsence => EnvObjects = {}
  /\ ns' = [ns EXCEPT !.verified = TRUE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, wk, fl>>
  /\ Mon

MarkDeleted ==
  /\ auth.phase = "Drained" /\ ns.verified /\ ~rsv.on
  /\ GDrainPending => pend = {}
  /\ auth' = [auth EXCEPT !.phase = "Deleted", !.ver = @ + 1]
  /\ fl' = [fl EXCEPT !.tomb = TRUE]
  /\ UNCHANGED <<coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, wk>>
  /\ Mon

Acknowledge ==
  /\ auth.phase = "Deleted" /\ ~fl.ack
  /\ fl' = [fl EXCEPT !.ack = TRUE, !.reserve = FALSE]
  /\ UNCHANGED <<auth, coreVars, decVars, unitVars, cn, trafVars, scaleVars, barVars, secret, ns, wk>>
  /\ Mon

-----------------------------------------------------------------------------

Next ==
  \/ AgentAdvance \/ Deliver \/ IssueRequest \/ Certify \/ CertifySend \/ ApiConfirm \/ ApiReject \/ ApiFail
  \/ ReleaseDeferredConflict \/ ReportHeld \/ DeferredConflictAppears
  \/ RecordCompensation \/ CoreDelete \/ InvalidateRequest
  \/ \E a \in Attempts : Admit(a) \/ Deny(a) \/ Timeout(a) \/ Crash(a) \/ StoreUnit(a)
                         \/ StoreUpdate(a) \/ StoreWeighted(a) \/ StoreSecret(a) \/ Refuse(a)
                         \/ RefuseAtAdmission(a) \/ AnswerLost(a) \/ LateAdmit(a) \/ LateDrop(a) \/ SettleAbsent(a) \/ StoreStatus(a)
                         \/ ResolveRead(a) \/ Forget(a) \/ RetryCreate(a)
                         \/ DeliverResult(a) \/ ReadUID(a) \/ PreconditionMoved(a) \/ AuditEvidence(a)
                         \/ ReadAbsent(a) \/ ReadPreexisting(a) \/ StoreAnalysis(a)
                         \/ StoreRename(a) \/ SendApply(a) \/ StoreBack(a)
  \/ ResolveWrite \/ SendUpdate \/ \E u \in Units : SendBack(u) \/ ForeignWrite(u)
  \/ \E u \in Units : CleanupPatch(u) \/ Issue(u) \/ CollectSecret(u) \/ RootReady(u)
                      \/ DeleteRoot(u) \/ FinalizeRoot(u) \/ WorkerHeal(u)
                      \/ RecreateChain(u) \/ KedaDecide(u) \/ HpaDecide(u, 1) \/ HpaDecide(u, 2) \/ KedaAdmit(u)
                      \/ KedaLand(u) \/ HpaAdmit(u) \/ HpaLand(u) \/ ApplyInterceptorRoute(u) \/ AddonScaledObject(u) \/ ProveInterceptor(u)
                      \/ RouteToInterceptor(u) \/ FenceForService(u) \/ RouteToService(u) \/ Wake(u) \/ Doze(u)
                      \/ (\E x \in Routers : InstallRoute(x, u)) \/ DropInterceptorRoute(u) \/ RaiseFloor(u)
                      \/ OpDecide(u) \/ OpAdmit(u) \/ OpLand(u)
                      \/ \E m \in {"manual", "hpa", "http0"} : SetMode(u, m)
                      \/ CreateAdmit(u, 0) \/ CreateAdmit(u, 2) \/ CreateLand(u) \/ RemoveLastFinalizer(u)
                      \/ DeleteScaledObject(u) \/ \E b, f \in BOOLEAN : DeleteObject(u, b, f)
                      \/ \E v \in Units : Retarget(u, v)
  \/ Prepare \/ Takeover \/ GenReady \/ RewriteReused(dec.confirmed) \/ RewriteReused(dec.candidate)
  \/ \E l \in Leaders : CommitRetire(l) \/ \E u \in Units : PlanRetire(l, u)
  \/ BeginPromotion \/ SwitchServers \/ StartCanary \/ PublishSend \/ PatchLand \/ SecondWeightWriter \/ VerifyEndpoints
  \/ VerifyTraffic \/ StartAnalysis \/ SendAnalysis \/ DeliverAnalysis \/ CommitVerified \/ Lose
  \/ Recreate \/ Resume \/ SwitchStable \/ DropWeighted \/ DeleteStaleRoute \/ SwitchWorker \/ WorkerFail
  \/ LearnAnswer \/ Requery \/ DetectFailure \/ CompensateEnded \/ Restore \/ RestoreDone \/ Abandon
  \/ AbandonOnLost \/ RollForward \/ CommitActivation \/ Supersede
  \/ \E x \in Routers : Propagate(x) \/ \E u \in Units : Forward(x, u) \/ Answer(x, u)
  \/ RequestPause \/ ApplyPause \/ CertifyPause \/ Unpause \/ ResumeDone
  \/ Close \/ Drain \/ DeleteAppNs \/ \E S \in Listings : ListApp(S)
  \/ DeleteListed \/ FinalizeApp \/ DeleteExecNs \/ VerifyAbsence \/ MarkDeleted \/ Acknowledge

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Safety.

\* The record's version only grows and is only compared for equality with a
\* version read earlier, so the view keeps whether each read is still
\* current instead of the numbers. Safety configurations use it.
View ==
  <<[auth EXCEPT !.ver = 0], core, dec,
    [l \in Leaders |-> [plan[l] EXCEPT !.ver = (plan[l].ver = auth.ver)]],
    st, retired, snap, urv, lw, cn, rt, inflight, sc, pz, att, pend,
    [rsv EXCEPT !.ver = (rsv.ver = auth.ver)], secret, ns, wk, fl, mon>>

TypeOK ==
  /\ auth.phase \in {"Open", "Closing", "Drained", "Deleted"} /\ auth.applied <= auth.gen
  /\ core.desired \in Revs /\ core.delivered \in Revs /\ core.delivered <= core.desired
  /\ core.active \in Revs
  /\ dec.confirmed \in Revs /\ dec.candidate \in 0..NRev
  /\ dec.phase \in {"idle", "preparing", "promoting", "compensating", "compensated", "abandoned"}
  /\ dec.ab \in 0..NRev
  /\ \A u \in Units : st[u] \in UnitStates /\ sc[u].rep \in 0..2 /\ sc[u].chains \in 0..2 /\ sc[u].floor \in 0..2
                      /\ sc[u].ka >= -1 /\ sc[u].ha >= -1 /\ sc[u].hr \in BOOLEAN
                      /\ sc[u].dep \in {"present", "deleting", "absent"} /\ sc[u].cr \in {-1, 0, 2}
                      /\ sc[u].cu \in BOOLEAN /\ sc[u].sod \in BOOLEAN /\ sc[u].od \in -1..2 /\ sc[u].oa >= -1 /\ sc[u].ou \in BOOLEAN
  /\ retired \subseteq Units
  /\ \A r \in Revs : \A c \in Comps : snap[r][c] \in UnitsOrNone
  /\ \A u \in Units : lw[u] \in Revs
  /\ cn.pub \in Steps /\ cn.vstep \in -1..NSteps /\ cn.frozen \in -1..NSteps
  /\ cn.phase \in {"idle", "starting", "progress", "recovering", "switching", "full"}
  /\ pend \subseteq Attempts /\ \A a \in pend : att[a].st # "free"
  /\ inflight \subseteq Routers \X Units \X {"svc", "icpt"}
  /\ \A d \in Units : secret[d] \in UnitsOrNone
  /\ wk.active \in Units /\ \A u \in Units : wk.vals[u] \in 0..NRev
  /\ fl.held \subseteq Units \X {1, 2} /\ fl.fails \in 0..MaxOpFailures /\ fl.dconf \in BOOLEAN /\ fl.dlate \in BOOLEAN /\ fl.dseen \in BOOLEAN /\ core.held \in BOOLEAN

NoForeignMutation == ~fl.foreignHit
NoResurrection == ~fl.leaked
NoStaleMutation == ~fl.stale

\* Deleted only with every object gone, no pending write and the tomb.
NoFalseDeletion ==
  auth.phase = "Deleted" => EnvObjects = {} /\ pend = {} /\ fl.tomb
\* After Deleted nothing of the environment ever appears again.
NoLateEffect == [][auth.phase = "Deleted" => EnvObjects' = {}]_vars

RetirementIsMonotonic ==
  \A u \in retired : st[u] \in {"Retiring", "Terminating", "Gone"} /\ u \notin TrueProtected

NoLiveChildDeleted ==
  Open => \A u \in TrueProtected : u \in Units => st[u] \in {"none", "Preparing", "Retained"}

\* A root that is gone never gets a dependent again.
NoLateDependent ==
  [][\A u \in Units : st[u] = "Gone" => \A d \in Units : (secret'[d] = u => secret[d] = u)]_vars

\* The interceptor gets a host only while it routes it to the workload through
\* an InterceptorRoute.
InterceptorRoutesItsHosts ==
  \A u \in Units : (u[2] = "srv" /\ st[u] \in {"Preparing", "Retained"} /\ On("scale")
                    /\ (sc[u].route = "icpt" \/ ~OnService(u))) =>
     sc[u].tbl /\ sc[u].iroute

SingleScaleChain ==
  \A u \in Units : (u[2] = "srv" /\ st[u] \in {"Preparing", "Retained"} /\ On("scale")) =>
     sc[u].chains = 1 /\ sc[u].target = u

\* The served path keeps the capacity it requires until an authorized
\* transition (pause certified, or the interceptor proven under HTTP at zero).
ScaleCapacity ==
  (Open /\ ~Paused /\ On("scale")) => \A u \in Installed : sc[u].rep >= Required(u)

\* The deletion of a ScaledObject ends the pause of its workload.
ScaleTransitionSafe ==
  pz.cert => \A u \in Units : (u[2] = "srv" /\ Live(st[u]) /\ ~sc[u].sod) => sc[u].rep = 0

StablePathAvailable ==
  (Open /\ ~Paused) => \A x \in Routers : Eff(rt[x]) # {} /\ \A u \in Eff(rt[x]) : UsableAt(x, u)

NoTrafficCut == (Open /\ ~Paused) => \A q \in inflight : UsableAt(q[1], q[2])

\* Public traffic through the stable route reaches only a revision the core
\* activated: the cell certifies its candidate with no public traffic, and the
\* stable route moves to it once the core made it ACTIVE. The weighted
\* routes of a canary are left to WeightsFollowCertification. The model starts
\* from an activated revision 1: a component with no confirmed instance, whose
\* stable route leads to its candidate's ready pods, is FirstRoute.tla's.
StableRouteServesActivated ==
  \A x \in Routers :
    rt[x].w = 0 => \A s \in Eff(rt[x]) : \E r \in Revs : core.terminal[r] = "active" /\ s = SrvOf(r)

\* Only a canary weighs public traffic, so the weighted route is the one public path
\* to a revision the core has not activated.
WeightsOnlyInCanary ==
  /\ cn.w # 0 => On("canary")
  /\ \A x \in Routers : rt[x].w # 0 => On("canary")

\* The weights follow the certification: never more than one step beyond the
\* certified one, never beyond the frozen step in recovery.
WeightsFollowCertification ==
  /\ cn.w # 0 /\ cn.phase = "progress" => cn.pub <= cn.vstep + 1
  /\ cn.w # 0 /\ cn.phase = "recovering" /\ cn.frozen >= 0 => cn.pub <= cn.frozen

\* Recovery resumes only on the exact frozen step, certified in the current
\* generation, published on the current object.
ExactSafeStepRecovery ==
  [][cn.phase = "recovering" /\ cn'.phase = "progress" =>
       (cn.pub = cn.frozen /\ cn.vstep = cn.frozen /\ cn.vgen = cn.gen /\ cn.w # 0)]_vars
\* An advance is written only from a step certified in the current generation.
NoAdvanceBeforeRecert ==
  [][(cn'.patch.on /\ ~cn.patch.on /\ cn'.patch.step > cn.vstep) =>
       (cn.vgen = cn.gen /\ cn.pub = cn.vstep /\ cn.phase = "progress")]_vars
\* A certification is of the current generation and object.
CertifiedIsCurrent ==
  [][cn'.vstep # cn.vstep /\ cn'.vstep >= 0 => (cn'.vstep <= cn.pub /\ cn.ev.gen = cn.gen /\ cn.ev.w = cn.w)]_vars

\* An effective pause ends only by the administrator; a queued request is
\* never consumed without the pause taking effect, and takes effect only
\* outside a promotion.
PauseKept == [][pz.eff /\ ~pz'.eff => Unpause]_vars
PauseRequestKept == [][pz.req /\ ~pz'.req => pz'.eff]_vars
PauseAfterPromotion == [][~pz.eff /\ pz'.eff => (dec.phase = "idle" /\ dec.candidate = 0)]_vars

\* After a compensation the served content is the confirmed one.
CompensationRestoresContent ==
  (Open /\ dec.phase \in {"compensated", "abandoned"} /\ dec.known # "confirmed") =>
    /\ cn.stable = SrvOf(dec.confirmed) /\ wk.active = WrkOf(dec.confirmed)
    /\ \A u \in SnapUnits(dec.confirmed) : st[u] = "Retained"
    /\ dec.phase = "compensated" => \A x \in Routers : Eff(rt[x]) \subseteq {SrvOf(dec.confirmed)}

\* A candidate the core certified can be confirmed: no object it defers is held by
\* another owner (Applier.DeferredRefusal, Certify), unless the owner took it after the
\* certification (dlate): then Confirm stalls on it (NoConfirmWhileHeld).
\* While another owner holds an object the candidate defers, and held it before the
\* certification, the core does not activate the candidate and the cell does not learn
\* it confirmed.
HeldIsNeverConfirmed ==
  (dec.candidate # 0 /\ fl.dconf /\ ~fl.dlate) =>
    /\ core.active # dec.candidate
    /\ dec.known # "confirmed"

\* Whenever the object was taken, the cell never confirms the candidate, nor writes its
\* values on the root it reuses, while the object is held: the confirmation stalls.
NoConfirmWhileHeld ==
  [][(dec.candidate # 0 /\ dec'.candidate = 0 /\ dec'.confirmed = dec.candidate) => ~fl.dconf]_vars

\* Once reported, the refusal stays in the status while it lasts and the candidate is
\* still promoting: it is not dropped in silence.
HeldStaysReported ==
  [][(core.held /\ ~core'.held) => (~fl.dconf' \/ dec'.phase # "promoting" \/ dec'.candidate # dec.candidate)]_vars

\* A refusal that lasts is reported: a promoting candidate whose deferred object another
\* owner holds ends with its status saying so, unless the owner lets go first or the
\* candidate ends.
HeldIsReported ==
  (Open /\ dec.phase = "promoting" /\ CandidateServes /\ fl.dconf)
    ~> (core.held \/ ~fl.dconf \/ dec.phase # "promoting")

CertifiedIsConfirmable ==
  (Open /\ dec.phase = "promoting" /\ dec.candidate # 0 /\ core.cert.on /\ core.cert.rev = dec.candidate /\ ~fl.dlate)
    => ~fl.dconf

\* At rest, the confirmed revision's worker root runs that revision's values.
ConfirmedServesItsOwn ==
  (Open /\ dec.phase = "idle" /\ dec.candidate = 0 /\ dec.confirmed # 0) =>
    wk.vals[WrkOf(dec.confirmed)] = dec.confirmed

\* Each activation is the current intent, on a certification that answers the
\* current request, for a cell that served the candidate when it certified.
ActivationSound ==
  [][ApiConfirm => (/\ ~core.deleting /\ core.cert.rev = core.desired
                    /\ core.req.valid /\ core.cert.req = core.req.id)]_vars

\* The core's ACTIVE revision keeps its content in the cell.
ActiveContentKept == Open => \A u \in SnapUnits(core.active) : st[u] \in {"Preparing", "Retained"}

\* What the cell knows of its candidate is what the core recorded: confirmed
\* only for an operation that activated it, ended only for one that ended
\* without activating it.
KnownIsTheTerminal ==
  dec.candidate # 0 =>
    /\ dec.known = "confirmed" => core.terminal[dec.candidate] = "active"
    /\ dec.known = "ended" => core.terminal[dec.candidate] \notin {"none", "active"}

\* The cell never gives up a candidate the core activated.
NoAbandonedActivation == dec.phase = "abandoned" => core.terminal[dec.ab] # "active"

-----------------------------------------------------------------------------
\* Progress (section 11.4). Hypotheses, each explicit: the API server is
\* eventually healthy (strong fairness on storage of a write admitted again
\* and again); evidence of a crashed write eventually exists (AssumeEvidence);
\* the garbage collector, the namespace controller, KEDA, the HPA, the
\* analysis controller and the routers keep acting; the worker of a feasible
\* candidate eventually heals; the administrator eventually stops toggling the
\* pause (AdminSettles).

AdminSettles == <>[][~(RequestPause \/ Unpause)]_vars
EnvironmentSettles ==
  <>[][~(Lose \/ WorkerFail \/ InvalidateRequest \/ \E a \in Attempts : Crash(a) \/ Timeout(a))]_vars

StoreAny(a) == StoreUnit(a) \/ StoreUpdate(a) \/ StoreWeighted(a) \/ StoreSecret(a) \/ StoreAnalysis(a) \/ StoreStatus(a)
                \/ StoreRename(a) \/ StoreBack(a)

Fairness ==
  /\ \A a \in Attempts : /\ WF_vars(Admit(a) \/ Deny(a)) /\ SF_vars(StoreAny(a))
                         /\ WF_vars(ResolveRead(a)) /\ WF_vars(Forget(a))
                         /\ WF_vars(DeliverResult(a)) /\ WF_vars(ReadUID(a))
                         /\ WF_vars(PreconditionMoved(a)) /\ WF_vars(AuditEvidence(a))
                         /\ WF_vars(SendApply(a)) /\ WF_vars(SettleAbsent(a)) /\ WF_vars(LateAdmit(a) \/ LateDrop(a))
  /\ WF_vars(ResolveWrite)
  /\ \A u \in Units : /\ WF_vars(CollectSecret(u)) /\ WF_vars(RootReady(u)) /\ WF_vars(DeleteRoot(u))
                      /\ WF_vars(FinalizeRoot(u)) /\ WF_vars(WorkerHeal(u)) /\ WF_vars(KedaLand(u))
                      /\ WF_vars(HpaLand(u)) /\ WF_vars(KedaAdmit(u)) /\ WF_vars(HpaAdmit(u)) /\ WF_vars(Issue(u)) /\ WF_vars(CleanupPatch(u))
                      /\ WF_vars(SendBack(u))
  /\ WF_vars(Close) /\ WF_vars(Drain) /\ WF_vars(DeleteAppNs) /\ WF_vars(ListApp(AppObjects))
  /\ WF_vars(DeleteListed) /\ WF_vars(FinalizeApp) /\ WF_vars(DeleteExecNs)
  /\ WF_vars(VerifyAbsence) /\ WF_vars(MarkDeleted) /\ WF_vars(Acknowledge) /\ WF_vars(GenReady)
  /\ WF_vars(Deliver) /\ WF_vars(IssueRequest) /\ WF_vars(Certify) /\ WF_vars(CertifySend) /\ WF_vars(ApiConfirm \/ ApiReject) /\ WF_vars(ReportHeld)
  \* The progress deadline of an operation whose cell compensated runs out: the
  \* cell serves the confirmed revision and reports no progress of the candidate.
  /\ WF_vars(ApiFail /\ dec.phase = "compensated")
  /\ WF_vars(RecordCompensation) /\ WF_vars(Prepare) /\ WF_vars(RewriteReused(dec.confirmed)) /\ WF_vars(StartCanary) /\ WF_vars(BeginPromotion) /\ WF_vars(SwitchServers) /\ WF_vars(PublishSend)
  /\ WF_vars(PatchLand) /\ WF_vars(VerifyEndpoints) /\ WF_vars(VerifyTraffic) /\ WF_vars(StartAnalysis) /\ WF_vars(SendAnalysis)
  /\ WF_vars(DeliverAnalysis) /\ WF_vars(CommitVerified) /\ WF_vars(Recreate) /\ WF_vars(Resume)
  /\ WF_vars(SwitchStable) /\ WF_vars(DropWeighted) /\ WF_vars(DeleteStaleRoute) /\ WF_vars(SwitchWorker)
  /\ WF_vars(LearnAnswer) /\ WF_vars(Requery) /\ WF_vars(DetectFailure) /\ WF_vars(CompensateEnded) /\ WF_vars(Restore)
  /\ WF_vars(RestoreDone) /\ WF_vars(Abandon) /\ WF_vars(RollForward) /\ WF_vars(CommitActivation)
  /\ WF_vars(Supersede) /\ WF_vars(ApplyPause) /\ WF_vars(CertifyPause) /\ WF_vars(ResumeDone)
  /\ \A u \in Units : WF_vars(KedaDecide(u)) /\ WF_vars(RouteToService(u)) /\ WF_vars(DropInterceptorRoute(u)) /\ WF_vars(RaiseFloor(u))
  /\ \A x \in Routers : WF_vars(Propagate(x)) /\ \A u \in Units : WF_vars(Answer(x, u))
  /\ \A l \in Leaders : WF_vars(\E u \in Units : PlanRetire(l, u)) /\ WF_vars(CommitRetire(l))

FairSpec == Spec /\ Fairness

\* The same, with an owner that lets go of the object it holds at some point.
FairSpecReleased == FairSpec /\ WF_vars(ReleaseDeferredConflict)

\* The same, with a core that ends an operation in flight at some point (its progress
\* deadline), and an owner that may never let go.
FairSpecDeadline == FairSpec /\ WF_vars(ApiFail)

ServesRev(r) ==
  /\ cn.stable = SrvOf(r) /\ cn.w = 0 /\ wk.active = WrkOf(r)
  /\ \A x \in Routers : Eff(rt[x]) = {SrvOf(r)}

\* Every intent ends: active or compensated, and the cell serves the content
\* of the active revision, confirmed in both places.
Resolves ==
  (AdminSettles /\ EnvironmentSettles) =>
    <>[](/\ core.terminal[core.desired] # "none" /\ dec.candidate = 0
         /\ dec.confirmed = core.active /\ ServesRev(core.active))

\* Profile 1: an executable intent, with no failure, converges for good
\* (intent, confirmation, content, traffic).
Converges ==
  AdminSettles =>
    <>[](/\ core.active = core.desired /\ dec.confirmed = core.desired /\ dec.candidate = 0
         /\ ServesRev(core.desired))

\* Profile 2: an inexecutable intent ends compensated, or failed by the core,
\* with the confirmed content.
CompensationCompletes ==
  (AdminSettles /\ EnvironmentSettles) =>
    <>[](/\ core.terminal[core.desired] \in {"compensated", "failed"} /\ dec.candidate = 0
         /\ dec.phase = "idle" /\ ServesRev(dec.confirmed))

\* A root no role protects is retired, and its dependents are gone.
RetirementCompletes ==
  \A u \in Units : (Open /\ st[u] = "Retained" /\ u \notin TrueProtected)
                     ~> ((st[u] = "Gone" /\ \A d \in Units : secret[d] # u) \/ u \in TrueProtected \/ ~Open)

\* RetirementCompletes for the behaviors whose candidate is given up or activated for good: a
\* candidate held in compensated with a lost answer and no deadline (no ApiFail) keeps every
\* retirement waiting, for a reason that is not the one a scenario without the deadline checks.
RetirementCompletesOnceSettled == (<>[](dec.candidate = 0)) => RetirementCompletes

\* An entry a chain renamed to its attempt goes back to the stable manager,
\* or the object stops being the operator's to write (deleted, or the barrier
\* closed for the deletion of the environment). A conflict, a lost answer and
\* a change of leader only delay it.
HeldReleased ==
  EnvironmentSettles =>
    \A u \in Units : \A g \in 1..2 :
      (<<u, g>> \in fl.held) ~> (<<u, g>> \notin fl.held \/ ~Live(st[u]) \/ ~Open)

\* An attempt of the operator that the admission chain refused after the
\* barrier recorded it leaves the record, with no audit log (#1246).
AdmissionRefusalEnds ==
  \A a \in Attempts : (a \in pend /\ att[a].adm /\ att[a].prod = "op") ~> (a \notin pend)

\* With evidence, a deletion ends acknowledged and empty.
DeletionCompletes == core.deleting ~> (fl.ack /\ EnvObjects = {})

\* Without evidence for a crashed write, the deletion stays pending: no
\* Deleted, no ACK, the reserve kept.
LostStaysPending ==
  \A a \in Attempts :
    [](a \in pend /\ att[a].st = "dead" =>
         [](a \in pend /\ auth.phase # "Deleted" /\ ~fl.ack /\ fl.reserve))

\* Witness: the monitor never reaches the end of its sequence (must fail).
WitnessUnreached == mon < MonFinal
=============================================================================
