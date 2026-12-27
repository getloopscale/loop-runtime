------------------------- MODULE PendingConfiguration -------------------------
(*
 The operations one environment is asked for while another runs (#1628, plan
 section 3.1 and B24): a deploy carries a new release, a configuration change
 carries a new value of one kind (domain or scale here; pause and resume follow
 the same rules) and no release. One operation is in flight at a time, and at
 most one waits as pending (delivery_request_operation, 000113). A promote and a
 roll forward are deploys here: they carry a newer release.

 A revision's snapshot is the whole intent: a release and a value of each kind.
 The rules this module checks:
   - a change the plan or the validation refuses (HTTP 402, an invalid value) is
     refused when it is asked for, before any operation exists, so it never joins
     a set of folded changes. This module only sees changes that were accepted;
   - the API may render a deploy's snapshot before it asks for the operation,
     outside the environment's lock. The request names the configuration version
     it rendered, and the snapshot is used only while that version is the
     environment's; otherwise the deploy is rendered again when it starts;
   - an operation and the changes folded into it (folded_into_operation_id) are
     one set, applied as one revision. Inside a set, a change supersedes only a
     change of its own kind: scale supersedes scale, domain supersedes domain.
     Changes of different kinds stay in the set, each with its own operation,
     outcome and event;
   - a change with a deploy pending folds into it, and the deploy's snapshot takes
     its value. A change with a configuration change pending joins that set, and
     when the pending one is of its own kind it replaces it as the set's carrier;
   - a newer deploy supersedes a pending deploy and takes its folded changes; it
     folds a pending configuration set whole. Superseding a pending change instead
     loses it when the newer deploy fails;
   - an operation starts in two steps. Its turn makes it starting, with no
     revision; the decision worker then reads its render input, renders outside
     the database and records the render under the environment's lock, which
     refuses a render whose set of changes moved since it was read. A deploy
     whose snapshot was rendered at the environment's configuration version skips
     the render and starts in flight with it;
   - a configuration set renders the release the active revision serves, and its
     values are the active ones with the set's changes applied: a release that
     did not reach ACTIVE never reaches a cell through a change of configuration,
     and a change never carries a value of another kind that failed. A deploy
     renders its release with the desired value of each kind;
   - a change asked for while a deploy is starting folds into that deploy, even
     with another deploy pending; one asked for while a configuration set is
     starting waits as the pending set;
   - a render that cannot be made fails the starting operation: a deploy as on
     its release, handing its changes on, and a configuration set whole;
   - a set that succeeds ends every member as succeeded. A set whose apply fails
     because of a change it carries fails every member, each with that cause named
     in its own event, never as superseded. A deploy that fails because of its
     release does not fail its folded changes: the pending set takes them, a
     change of the same kind there superseding the older one, and with none
     pending they start as a set of their own on the active release;
   - a deploy that fails on its progress deadline, or by the generic fail, fails
     as on its release: the pending set starts next and is never superseded by
     the failure;
   - a pending deploy that is cancelled hands its folded changes on as a set of
     their own, pending. The database refuses to cancel a configuration change: a
     newer change of the same kind replaces it.

 A failed change stays the desired value of its kind (Kubernetes keeps a spec
 that failed to roll out): a later deploy renders it and may fail on it again,
 with that cause. A later configuration set does not carry it.

 Abstraction. Releases and values are numbers that grow with each request, so
 newer means larger, and an ACTIVE release exists from the start. Outside this
 module, each with the rule the migration follows:
   - a rollback to an earlier release: NeverBack and ServesTheNewest compare
     release numbers and do not hold for it. Slice 1 tests a rollback with a
     configuration change pending;
   - the repetition of a request under the same operation ID: the replay lookup
     runs before the configuration version check, so a repeated deploy answers
     replayed after a later change;
   - the cancellation of an operation in flight (section 4.7, compensation): its
     folded changes are handed on as on a failure of its release;
   - an environment with no ACTIVE release: a change with nothing to start on
     stays desired and its operation waits for the next deploy, which folds it.

 Mutants, one guard removed each:
   - FoldIntoDeploy = FALSE: a configuration change supersedes the pending deploy;
   - FoldIntoNewDeploy = FALSE: a deploy supersedes the pending configuration set;
   - RenderAtStart = FALSE: a pending configuration change takes the release of
     the operation in flight when it is asked for;
   - Reconcile = FALSE: the changes folded into a deploy whose release fails fail
     with it;
   - CheckVersion = FALSE: a deploy rendered before a configuration change starts
     with that snapshot after it;
   - SameKindOnly = FALSE: a configuration change supersedes the changes of every
     kind in its set;
   - DeadlineStartsPending = FALSE: a deploy that fails on its deadline supersedes
     the pending set, as the first draft of the progress deadline did.
   - RegistryFirst = FALSE: the hosts of a domain reach the cell's registration
     after its operation was recorded, so a revision carries a domain the cell's
     admission refuses (RegistryAdmitsEveryRevision).
   - CheckChanges = FALSE: the render is recorded although a change folded into
     the starting deploy after its input was read (SucceededIsServed);
   - SetRendersFromActive = FALSE: a configuration set renders the desired value
     of the kinds it does not change, a failed one included
     (CarriesOnlyItsChanges).
*)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxReleases,     \* releases, the one active at the start included
    MaxConfigs,      \* values of each kind, the one active at the start included
    MaxCancels,      \* cancellations of a pending deploy
    FoldIntoDeploy,
    FoldIntoNewDeploy,
    RenderAtStart,
    Reconcile,
    CheckVersion,
    SameKindOnly,
    DeadlineStartsPending,
    RegistryFirst,
    CheckChanges,
    SetRendersFromActive

Kinds == {"domain", "scale"}
None == 0
AtStart == 0          \* the release of a configuration operation that has not started
NoCause == "none"
Terminal == {"succeeded", "failed", "superseded", "cancelled"}
Base == [k \in Kinds |-> 1]
NoRender == [rel |-> 0, cfg |-> [k \in Kinds |-> 0], ver |-> 0]
NoRead == [id |-> None, rel |-> 0, cfg |-> [k \in Kinds |-> 0], mem |-> {}]

VARIABLES
    ops,             \* operation ID -> [kind, rel, cfg, val, state, by, folded, cause]
    inflight,        \* the operation in flight, or None
    pending,         \* the carrier of the set that waits, or None
    active,          \* the active revision's [rel, cfg]
    nextRel,         \* the newest release built
    wantCfg,         \* the desired value of each kind
    render,          \* a deploy snapshot rendered and not asked for yet, or NoRender
    failedRels,      \* releases whose deploy failed because of the release
    failedVals,      \* <<kind, value>> pairs whose apply failed
    cancels,
    registry,        \* the domain values whose hosts the cell's registration admits
    cfgVer,          \* the environment's configuration version: one more for each change
    rin              \* the render input the decision worker read, or NoRead

vars == <<ops, inflight, pending, active, nextRel, wantCfg, render, failedRels, failedVals, cancels, registry,
          cfgVer, rin>>

Ids == DOMAIN ops
NextId == Cardinality(Ids) + 1
IsConfig(f, i) == f[i].kind \in Kinds

Op(kind, rel, cfg, val, ver) ==
    [kind |-> kind, rel |-> rel, cfg |-> cfg, val |-> val, ver |-> ver, state |-> "pending",
     by |-> None, folded |-> None, cause |-> NoCause]

LiveF(f, i) == f[i].state \notin Terminal
FoldedF(f, c) == {i \in DOMAIN f : f[i].folded = c /\ LiveF(f, i)}
MembersF(f, c) == {c} \cup FoldedF(f, c)
Live(i) == LiveF(ops, i)
FoldedInto(c) == FoldedF(ops, c)

\* The newest value of kind k among the members S, or d when none has kind k.
ValOf(f, S, k, d) ==
    LET V == {f[m].val : m \in {x \in S : f[x].kind = k}}
    IN IF V = {} THEN d ELSE CHOOSE v \in V : \A w \in V : w <= v

\* c takes its turn: a deploy whose snapshot was rendered at the environment's
\* configuration version is in flight with it; any other operation is starting,
\* for the decision worker to render.
Start(f, c) ==
    IF f[c].kind = "deploy" /\ (CheckVersion => f[c].ver = cfgVer)
    THEN [f EXCEPT ![c].state = "in_flight"]
    ELSE [f EXCEPT ![c].state = "starting"]

\* What the render of the starting operation c makes from the active revision a and
\* the desired values w: a configuration set takes the release a serves and the
\* values it does not change from a; a deploy renders the desired values.
RenderOf(f, c, a, w) ==
    [rel |-> IF f[c].rel = AtStart THEN a.rel ELSE f[c].rel,
     cfg |-> IF f[c].kind = "deploy" THEN w
             ELSE [k \in Kinds |-> ValOf(f, MembersF(f, c), k, IF SetRendersFromActive THEN a.cfg[k] ELSE w[k])]]

\* Whether the change m is displaced by a newer change of kind k.
Displaced(f, m, k) == IsConfig(f, m) /\ (SameKindOnly => f[m].kind = k)

Init ==
    /\ ops = [i \in {} |-> None]
    /\ inflight = None /\ pending = None
    /\ active = [rel |-> 1, cfg |-> Base]
    /\ nextRel = 1 /\ wantCfg = Base
    /\ render = NoRender
    /\ failedRels = {} /\ failedVals = {}
    /\ cancels = 0
    /\ registry = {Base["domain"]}
    /\ cfgVer = 0 /\ rin = NoRead

\* The API renders a deploy of a new release with the desired configuration it reads.
RenderDeploy ==
    /\ render = NoRender /\ nextRel < MaxReleases
    /\ nextRel' = nextRel + 1
    /\ render' = [rel |-> nextRel + 1, cfg |-> wantCfg, ver |-> cfgVer]
    /\ UNCHANGED <<ops, inflight, pending, active, wantCfg, failedRels, failedVals, cancels, registry, cfgVer, rin>>

\* The request of a rendered deploy. Its snapshot names the configuration version
\* it was rendered at, and Start uses it only while that is the environment's.
RequestDeploy ==
    /\ render # NoRender
    /\ render' = NoRender
    /\ LET id == NextId
                f == [i \in Ids \cup {id} |-> IF i = id THEN Op("deploy", render.rel, render.cfg, 0, render.ver) ELSE ops[i]]
                P == pending
            IN IF inflight = None
               THEN /\ ops' = Start(f, id)
                    /\ inflight' = id /\ pending' = None
               ELSE /\ pending' = id /\ inflight' = inflight
                    /\ ops' = [i \in DOMAIN f |->
                                 IF P = None THEN f[i]
                                 ELSE IF i = P /\ f[P].kind = "deploy"
                                 THEN [f[i] EXCEPT !.state = "superseded", !.by = id]
                                 ELSE IF i \in MembersF(f, P) /\ (f[P].kind = "deploy" \/ FoldIntoNewDeploy)
                                 THEN [f[i] EXCEPT !.folded = id]
                                 ELSE IF i \in MembersF(f, P)
                                 THEN [f[i] EXCEPT !.state = "superseded", !.by = id, !.folded = None]
                                 ELSE f[i]]
    /\ UNCHANGED <<active, nextRel, wantCfg, failedRels, failedVals, cancels, registry, cfgVer, rin>>

RequestConfig(k) ==
    /\ wantCfg[k] < MaxConfigs
    /\ LET c == wantCfg[k] + 1
           rel == IF inflight # None /\ ~RenderAtStart THEN ops[inflight].rel ELSE AtStart
           id == NextId
           f == [i \in Ids \cup {id} |-> IF i = id THEN Op(k, rel, Base, c, 0) ELSE ops[i]]
           P == pending
           I == inflight
       IN /\ wantCfg' = [wantCfg EXCEPT ![k] = c]
          /\ cfgVer' = cfgVer + 1
          \* A domain's hosts go into the registration before its operation exists,
          \* in the request: every revision that can carry the domain is admitted.
          /\ registry' = IF k = "domain" /\ RegistryFirst THEN registry \cup {c} ELSE registry
          /\ CASE inflight = None ->
                    /\ ops' = Start(f, id)
                    /\ inflight' = id /\ pending' = None
               [] f[I].state = "starting" /\ f[I].kind = "deploy" ->
                    \* The deploy has no revision yet: its render carries the change,
                    \* even with another deploy pending.
                    /\ ops' = [i \in DOMAIN f |->
                                 IF i = id THEN [f[i] EXCEPT !.folded = I]
                                 ELSE IF i \in FoldedF(f, I) /\ Displaced(f, i, k)
                                 THEN [f[i] EXCEPT !.state = "superseded", !.by = id, !.folded = None]
                                 ELSE f[i]]
                    /\ UNCHANGED <<inflight, pending>>
               [] P = None ->
                    /\ ops' = f
                    /\ pending' = id /\ inflight' = inflight
               [] f[P].kind = "deploy" /\ FoldIntoDeploy ->
                    \* The change folds into the pending deploy; an older change
                    \* of its kind folded there is superseded by it.
                    /\ ops' = [i \in DOMAIN f |->
                                 IF i = id THEN [f[i] EXCEPT !.folded = P]
                                 ELSE IF i = P THEN [f[i] EXCEPT !.cfg[k] = c]
                                 ELSE IF i \in FoldedF(f, P) /\ Displaced(f, i, k)
                                 THEN [f[i] EXCEPT !.state = "superseded", !.by = id, !.folded = None]
                                 ELSE f[i]]
                    /\ UNCHANGED <<inflight, pending>>
               [] f[P].kind = "deploy" ->
                    /\ ops' = [i \in DOMAIN f |->
                                 IF i \in MembersF(f, P)
                                 THEN [f[i] EXCEPT !.state = "superseded", !.by = id, !.folded = None]
                                 ELSE f[i]]
                    /\ pending' = id /\ inflight' = inflight
               [] OTHER ->
                    \* A configuration set waits. The change joins it; when the
                    \* carrier is displaced, the change carries the set.
                    LET carrier == IF Displaced(f, P, k) THEN id ELSE P
                    IN /\ ops' = [i \in DOMAIN f |->
                                    IF i = id THEN [f[i] EXCEPT !.folded = IF carrier = id THEN None ELSE P]
                                    ELSE IF i \in MembersF(f, P) /\ Displaced(f, i, k)
                                    THEN [f[i] EXCEPT !.state = "superseded", !.by = id, !.folded = None]
                                    ELSE IF i \in MembersF(f, P) /\ carrier = id
                                    THEN [f[i] EXCEPT !.folded = id]
                                    ELSE f[i]]
                       /\ pending' = carrier /\ inflight' = inflight
    /\ UNCHANGED <<active, nextRel, render, failedRels, failedVals, cancels, rin>>

\* The user cancels the pending deploy. Its folded changes wait as a set of their own.
CancelPending ==
    /\ cancels < MaxCancels
    /\ pending # None /\ ops[pending].kind = "deploy"
    /\ LET M == FoldedInto(pending)
           h == IF M = {} THEN None ELSE CHOOSE m \in M : TRUE
       IN /\ ops' = [i \in Ids |->
                       IF i = pending THEN [ops[i] EXCEPT !.state = "cancelled", !.cause = "cancelled"]
                       ELSE IF i = h THEN [ops[i] EXCEPT !.folded = None, !.rel = AtStart]
                       ELSE IF i \in M THEN [ops[i] EXCEPT !.folded = h]
                       ELSE ops[i]]
          /\ pending' = h
    /\ cancels' = cancels + 1
    /\ UNCHANGED <<inflight, active, nextRel, wantCfg, render, failedRels, failedVals, registry, cfgVer, rin>>

\* Mutant RegistryFirst = FALSE: the hosts of a domain are written on their own,
\* after its operation was recorded.
AuthorizeLate ==
    /\ ~RegistryFirst
    /\ \E v \in 1..wantCfg["domain"] :
        /\ v \notin registry
        /\ registry' = registry \cup {v}
    /\ UNCHANGED <<ops, inflight, pending, active, nextRel, wantCfg, render, failedRels, failedVals, cancels,
                   cfgVer, rin>>

\* The decision worker reads the render input of the starting operation, outside
\* the lock: its release, its values and the changes it carries.
ReadRender ==
    /\ rin = NoRead
    /\ inflight # None /\ ops[inflight].state = "starting"
    /\ LET r == RenderOf(ops, inflight, active, wantCfg)
       IN rin' = [id |-> inflight, rel |-> r.rel, cfg |-> r.cfg, mem |-> MembersF(ops, inflight)]
    /\ UNCHANGED <<ops, inflight, pending, active, nextRel, wantCfg, render, failedRels, failedVals, cancels,
                   registry, cfgVer>>

\* The render is recorded under the lock: refused when the operation is not the one
\* starting any more, or when its changes moved since the read (the worker reads
\* again); otherwise the operation is in flight with what was rendered.
RecordRender ==
    /\ rin # NoRead
    /\ rin' = NoRead
    /\ IF inflight = rin.id /\ ops[inflight].state = "starting"
          /\ (CheckChanges => rin.mem = MembersF(ops, inflight))
       THEN ops' = [ops EXCEPT ![inflight].state = "in_flight", ![inflight].rel = rin.rel,
                               ![inflight].cfg = rin.cfg]
       ELSE UNCHANGED ops
    /\ UNCHANGED <<inflight, pending, active, nextRel, wantCfg, render, failedRels, failedVals, cancels,
                   registry, cfgVer>>

Outcomes == {"ok", "release", "deadline", "render"} \cup Kinds

\* The set in flight ends with outcome b: success, its release failed, its
\* progress deadline passed (delivery_fail_on_progress_deadline and the generic
\* fail), or the apply of a change of kind b it carries failed. A deploy past
\* its deadline fails as on its release; a configuration set past its deadline
\* fails whole, as on its apply. A starting operation ends only with b = "render",
\* a render that cannot be made: a deploy as on its release, a configuration set
\* whole, failing the values it carries.
Finish(b) ==
    /\ inflight # None
    /\ LET o == ops[inflight]
           M == FoldedInto(inflight)
           P == pending
           changed == {j \in Kinds : o.cfg[j] # active.cfg[j]}
           byRelease == b = "release" \/ (b \in {"deadline", "render"} /\ o.kind = "deploy")
           byApply == b \in Kinds \/ (b \in {"deadline", "render"} /\ o.kind # "deploy")
           failing == IF b = "render" THEN {<<ops[m].kind, ops[m].val>> : m \in MembersF(ops, inflight)}
                      ELSE {<<j, o.cfg[j]>> : j \in changed}
       IN /\ (b = "render") = (o.state = "starting")
          /\ (b = "release") => (o.kind = "deploy")
          /\ (b \in Kinds) => (b \in changed)
          /\ LET now == IF b = "ok" THEN [rel |-> o.rel, cfg |-> o.cfg] ELSE active
                 handOff == byRelease /\ Reconcile /\ M # {}
                 h == IF handOff /\ P = None THEN CHOOSE m \in M : TRUE ELSE None
                 newerInP(m) == P # None /\ \E x \in MembersF(ops, P) : IsConfig(ops, x) /\ ops[x].kind = ops[m].kind
                 ended(i) ==
                   IF i = inflight
                   THEN IF b = "ok" THEN [ops[i] EXCEPT !.state = "succeeded"]
                        ELSE [ops[i] EXCEPT !.state = "failed", !.cause = b]
                   ELSE IF i \notin M THEN ops[i]
                   ELSE IF b = "ok" THEN [ops[i] EXCEPT !.state = "succeeded"]
                   ELSE IF byApply \/ ~Reconcile THEN [ops[i] EXCEPT !.state = "failed", !.cause = b]
                   ELSE IF P = None
                   THEN IF i = h THEN [ops[i] EXCEPT !.folded = None, !.rel = AtStart]
                        ELSE [ops[i] EXCEPT !.folded = h]
                   ELSE IF newerInP(i)
                   THEN [ops[i] EXCEPT !.state = "superseded", !.folded = None,
                                       !.by = CHOOSE x \in MembersF(ops, P) : IsConfig(ops, x) /\ ops[x].kind = ops[i].kind]
                   ELSE [ops[i] EXCEPT !.folded = P]
                 dropsPending == b = "deadline" /\ o.kind = "deploy" /\ ~DeadlineStartsPending /\ P # None
                 e0 == [i \in Ids |-> ended(i)]
                 e == IF dropsPending
                      THEN [i \in Ids |-> IF i \in MembersF(ops, P)
                                          THEN [e0[i] EXCEPT !.state = "superseded", !.by = inflight, !.folded = None]
                                          ELSE e0[i]]
                      ELSE e0
                 next == IF dropsPending THEN None ELSE IF P # None THEN P ELSE h
             IN /\ active' = now
                /\ failedRels' = IF byRelease THEN failedRels \cup {o.rel} ELSE failedRels
                /\ failedVals' = IF byApply THEN failedVals \cup failing ELSE failedVals
                /\ ops' = IF next = None THEN e ELSE Start(e, next)
                /\ inflight' = next /\ pending' = None
    /\ UNCHANGED <<nextRel, wantCfg, render, cancels, registry, cfgVer, rin>>

Next ==
    \/ RenderDeploy \/ RequestDeploy \/ CancelPending
    \/ \E k \in Kinds : RequestConfig(k)
    \/ \E b \in Outcomes : Finish(b)
    \/ AuthorizeLate
    \/ ReadRender \/ RecordRender

Spec == Init /\ [][Next]_vars /\ WF_vars(\E b \in Outcomes : Finish(b)) /\ WF_vars(ReadRender \/ RecordRender)
SafetySpec == Init /\ [][Next]_vars

TypeOK ==
    /\ inflight \in Ids \cup {None}
    /\ pending \in Ids \cup {None}
    /\ (inflight = None) => (pending = None)
    /\ \A i \in Ids : ops[i].state \in Terminal \cup {"pending", "starting", "in_flight"}
    /\ \A i \in Ids : (ops[i].state = "starting") => i = inflight

\* Every operation that has not ended is in flight, pending, or folded into one of
\* those: none is orphaned.
NoOrphan ==
    \A i \in Ids : Live(i) =>
        \/ i = inflight \/ i = pending
        \/ (ops[i].folded # None /\ ops[i].folded \in {inflight, pending})

\* 1. A deploy that was asked for ends on its own terminal: it runs, a newer
\* deploy replaces it, or the user cancels it. A configuration change never drops it.
NoDeployLost ==
    \A i \in Ids : (ops[i].kind = "deploy" /\ ops[i].state = "superseded") =>
        ops[i].by > i /\ ops[ops[i].by].kind = "deploy"

\* A change of one kind never ends a change of another kind: only a newer change
\* of its own kind supersedes it, and it fails only with its own set (a change
\* it carries, or its deadline), never with a deploy's release.
IndependentKindsSurvive ==
    \A i \in Ids : IsConfig(ops, i) =>
        /\ (ops[i].state = "superseded") => ops[ops[i].by].kind = ops[i].kind
        /\ (ops[i].state = "failed") => ops[i].cause \in Kinds \cup {"deadline", "render"}

\* A set holds at most one live change of each kind: the newer one superseded the
\* older.
OneLivePerKind ==
    \A c \in {inflight, pending} \ {None} : \A k \in Kinds :
        Cardinality({m \in MembersF(ops, c) : ops[m].kind = k}) <= 1

\* A change that succeeded is served: the active value of its kind is it or newer.
SucceededIsServed ==
    \A i \in Ids : (IsConfig(ops, i) /\ ops[i].state = "succeeded") => active.cfg[ops[i].kind] >= ops[i].val

NewestSucceeded ==
    LET ok == {ops[i].rel : i \in {j \in Ids : ops[j].kind = "deploy" /\ ops[j].state = "succeeded"}}
    IN IF ok = {} THEN 1 ELSE CHOOSE r \in ok : \A s \in ok : s <= r

\* 2. With nothing running, the environment serves the desired value of each
\* kind unless that value's apply failed, and the newest release that succeeded.
ServesTheNewest ==
    (inflight = None) =>
        /\ \A k \in Kinds : active.cfg[k] = wantCfg[k] \/ <<k, wantCfg[k]>> \in failedVals
        /\ active.rel = NewestSucceeded

\* A release reaches a cell, in flight or active, only as a deploy of it or after
\* a deploy of it succeeded.
ServesOnlyDeployedReleases ==
    LET proven(r) == r = 1 \/ \E i \in Ids : ops[i].kind = "deploy" /\ ops[i].rel = r /\ ops[i].state = "succeeded"
    IN /\ proven(active.rel)
       /\ ((inflight # None /\ IsConfig(ops, inflight) /\ ops[inflight].state = "in_flight")
             => proven(ops[inflight].rel))

\* A configuration set in flight carries the active value of every kind it does not
\* change: never a desired value that failed, nor one of a change it does not hold.
CarriesOnlyItsChanges ==
    (inflight # None /\ IsConfig(ops, inflight) /\ ops[inflight].state = "in_flight") =>
        \A k \in Kinds : (\A m \in MembersF(ops, inflight) : ops[m].kind # k) =>
            ops[inflight].cfg[k] = active.cfg[k]

\* 4. The cell's registration admits the domain of every revision it may apply:
\* the active one, the one in flight, and a deploy that waits with its render.
RegistryAdmitsEveryRevision ==
    /\ active.cfg["domain"] \in registry
    /\ \A c \in {inflight, pending} \ {None} :
        (ops[c].kind = "deploy" \/ ops[c].state = "in_flight") => ops[c].cfg["domain"] \in registry

\* The served release and values never go back.
NeverBack == [][active'.rel >= active.rel /\ \A k \in Kinds : active'.cfg[k] >= active.cfg[k]]_vars

\* 3. An operation ends once: a terminal state never changes.
OneTerminal ==
    [][\A i \in Ids : ops[i].state \in Terminal => ops'[i].state = ops[i].state]_vars

\* Every operation ends.
EveryOperationEnds ==
    \A i \in 1..(MaxReleases + 2 * MaxConfigs) : (i \in Ids) ~> (i \in Ids /\ ops[i].state \in Terminal)
=============================================================================
