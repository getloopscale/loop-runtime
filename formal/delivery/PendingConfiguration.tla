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
   - an operation holds its intent only (kind, release, configuration) until it
     starts. The operation that becomes the next one to run is starting, with no
     revision: the API's decision worker renders it under the environment's lock
     and records its revision. A deploy renders its release with the desired
     configuration; a configuration set renders the active release with the
     active values and its own changes. A change asked for while a deploy is
     starting folds into that deploy, whose render will carry it, even when
     another deploy waits. The render is idempotent and resumed by the worker's
     next pass, so a starting operation always ends rendered or failed. A
     render that fails ends the set as a failure of a deploy's release (its
     folded changes are handed on) or of a configuration's apply (every member
     fails) would;
   - an operation and the changes folded into it (folded_into_operation_id) are
     one set, applied as one revision. Inside a set, a change supersedes only a
     change of its own kind: scale supersedes scale, domain supersedes domain.
     Changes of different kinds stay in the set, each with its own operation,
     outcome and event;
   - a change with a deploy pending folds into it, and the deploy's render takes
     its value. A change with a configuration change pending joins that set, and
     when the pending one is of its own kind it replaces it as the set's carrier;
   - a newer deploy supersedes a pending deploy and takes its folded changes; it
     folds a pending configuration set whole. Superseding a pending change instead
     loses it when the newer deploy fails;
   - a configuration set takes its release when it starts, from the active
     revision, and its values are the active ones with the set's changes applied:
     a release that did not reach ACTIVE never reaches a cell through a change of
     configuration, and a change never carries a value of another kind that failed;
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
     folded changes are handed on as on a failure of its release. A starting
     operation has no revision, so its cancellation, a deadline or the generic
     fail end it as a failed render would, with no command and no compensation;
   - an environment with no ACTIVE release: a change with nothing to start on
     stays desired and its operation waits for the next deploy, which folds it.

 The deletion of the environment (delivery_record_deletion, migration
 delivery_environment_deletion) is one transaction: it ends every operation that
 has not ended as cancelled, with ENVIRONMENT_DELETED, and from then on no
 operation is asked for and no revision is recorded (LD040). The operations
 that wait (the pending set's carrier, its members, the changes folded into the
 operation in flight) end first; the operation in flight, or starting, ends
 last, so its terminal transition finds nothing to hand on or to start.
 AllowDelete = FALSE leaves the deletion out, as every configuration but the
 deletion's does, so their state space is the one they were measured with.

 Mutants, one guard removed each:
   - FoldIntoDeploy = FALSE: a configuration change supersedes the pending deploy;
   - FoldIntoNewDeploy = FALSE: a deploy supersedes the pending configuration set;
   - RenderAtStart = FALSE: a pending configuration change takes the release of
     the operation in flight when it is asked for;
   - Reconcile = FALSE: the changes folded into a deploy whose release fails fail
     with it;
   - RenderEveryKind = FALSE: the worker renders only deploys, and a starting
     configuration set waits forever;
   - FoldIntoStartingDeploy = FALSE: a change asked for while a deploy is
     starting waits outside it, and the deploy's render carries it anyway;
   - SameKindOnly = FALSE: a configuration change supersedes the changes of every
     kind in its set;
   - DeadlineStartsPending = FALSE: a deploy that fails on its deadline supersedes
     the pending set, as the first draft of the progress deadline did;
   - CancelPendingFirst = FALSE: the deletion ends the operation in flight first,
     whose terminal transition starts the next operation, and then cancels the
     operations still pending;
   - RefuseAfterDelete = FALSE: an operation is still asked for after the deletion.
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
    RenderEveryKind,
    FoldIntoStartingDeploy,
    SameKindOnly,
    DeadlineStartsPending,
    AllowDelete,         \* the environment may be deleted
    CancelPendingFirst,
    RefuseAfterDelete

Kinds == {"domain", "scale"}
None == 0
AtStart == 0          \* the release of a configuration operation that has not started
NoCause == "none"
Terminal == {"succeeded", "failed", "superseded", "cancelled"}
Base == [k \in Kinds |-> 1]

VARIABLES
    ops,             \* operation ID -> [kind, rel, cfg, val, state, by, folded, cause]
    inflight,        \* the operation in flight, or None
    pending,         \* the carrier of the set that waits, or None
    active,          \* the active revision's [rel, cfg]
    nextRel,         \* the newest release built
    wantCfg,         \* the desired value of each kind
    failedRels,      \* releases whose deploy failed because of the release
    failedVals,      \* <<kind, value>> pairs whose apply failed
    cancels,
    deleted          \* the environment's deletion was recorded

vars == <<ops, inflight, pending, active, nextRel, wantCfg, failedRels, failedVals, cancels, deleted>>

\* No operation is asked for once the deletion was recorded (LD040).
Open == ~deleted \/ ~RefuseAfterDelete

Ids == DOMAIN ops
NextId == Cardinality(Ids) + 1
IsConfig(f, i) == f[i].kind \in Kinds

Op(kind, rel, cfg, val) ==
    [kind |-> kind, rel |-> rel, cfg |-> cfg, val |-> val, state |-> "pending",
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

\* c is the next operation to run: it starts, with no revision yet.
Start(f, c) == [f EXCEPT ![c].state = "starting"]

\* Whether the change m is displaced by a newer change of kind k.
Displaced(f, m, k) == IsConfig(f, m) /\ (SameKindOnly => f[m].kind = k)

Init ==
    /\ ops = [i \in {} |-> None]
    /\ inflight = None /\ pending = None
    /\ active = [rel |-> 1, cfg |-> Base]
    /\ nextRel = 1 /\ wantCfg = Base
    /\ failedRels = {} /\ failedVals = {}
    /\ cancels = 0
    /\ deleted = FALSE

\* A deploy of a new release is asked for. It is rendered when it starts.
RequestDeploy ==
    /\ Open
    /\ nextRel < MaxReleases
    /\ nextRel' = nextRel + 1
    /\ LET id == NextId
           f == [i \in Ids \cup {id} |-> IF i = id THEN Op("deploy", nextRel + 1, Base, 0) ELSE ops[i]]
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
    /\ UNCHANGED <<active, wantCfg, failedRels, failedVals, cancels, deleted>>

RequestConfig(k) ==
    /\ Open
    /\ wantCfg[k] < MaxConfigs
    /\ LET c == wantCfg[k] + 1
           rel == IF inflight # None /\ ~RenderAtStart THEN ops[inflight].rel ELSE AtStart
           id == NextId
           f == [i \in Ids \cup {id} |-> IF i = id THEN Op(k, rel, Base, c) ELSE ops[i]]
           P == pending
       IN /\ wantCfg' = [wantCfg EXCEPT ![k] = c]
          /\ CASE inflight = None ->
                    /\ ops' = Start(f, id)
                    /\ inflight' = id /\ pending' = None
               [] FoldIntoStartingDeploy /\ f[inflight].state = "starting" /\ f[inflight].kind = "deploy" ->
                    \* The deploy has no revision yet: the change folds into it, and
                    \* an older change of its kind folded there is superseded by it.
                    /\ ops' = [i \in DOMAIN f |->
                                 IF i = id THEN [f[i] EXCEPT !.folded = inflight]
                                 ELSE IF i \in FoldedF(f, inflight) /\ Displaced(f, i, k)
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
    /\ UNCHANGED <<active, nextRel, failedRels, failedVals, cancels, deleted>>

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
    /\ UNCHANGED <<inflight, active, nextRel, wantCfg, failedRels, failedVals, deleted>>

\* The worker renders the starting operation under the environment's lock: a
\* deploy with its release and the desired configuration, a configuration set
\* with the active release, the active values and its own changes.
RenderStart ==
    /\ ~deleted
    /\ inflight # None /\ ops[inflight].state = "starting"
    /\ RenderEveryKind \/ ops[inflight].kind = "deploy"
    /\ LET c == inflight
           o == ops[c]
       IN ops' = [ops EXCEPT ![c].state = "in_flight",
                             ![c].rel = IF o.rel = AtStart THEN active.rel ELSE o.rel,
                             ![c].cfg = IF o.kind = "deploy" THEN wantCfg
                                        ELSE [k \in Kinds |-> ValOf(ops, MembersF(ops, c), k, active.cfg[k])]]
    /\ UNCHANGED <<inflight, pending, active, nextRel, wantCfg, failedRels, failedVals, cancels, deleted>>

Outcomes == {"ok", "release", "deadline", "render"} \cup Kinds

\* The set in flight ends with outcome b: success, its release failed, its
\* progress deadline passed (delivery_fail_on_progress_deadline and the generic
\* fail), or the apply of a change of kind b it carries failed. A deploy past
\* its deadline fails as on its release; a configuration set past its deadline
\* fails whole, as on its apply. A render that fails ends a starting operation the
\* same way.
Finish(b) ==
    /\ inflight # None
    /\ LET o == ops[inflight]
           M == FoldedInto(inflight)
           P == pending
           changed == {j \in Kinds : o.cfg[j] # active.cfg[j]}
           byRelease == b = "release" \/ (b \in {"deadline", "render"} /\ o.kind = "deploy")
           byApply == b \in Kinds \/ (b \in {"deadline", "render"} /\ o.kind # "deploy")
           members == {m \in MembersF(ops, inflight) : IsConfig(ops, m)}
       IN /\ (b = "render") = (o.state = "starting")
          /\ (b = "render") => (RenderEveryKind \/ o.kind = "deploy")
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
                /\ failedVals' = IF ~byApply THEN failedVals
                                 ELSE IF b = "render" THEN failedVals \cup {<<ops[m].kind, ops[m].val>> : m \in members}
                                 ELSE failedVals \cup {<<j, o.cfg[j]>> : j \in changed}
                /\ ops' = IF next = None THEN e ELSE Start(e, next)
                /\ inflight' = next /\ pending' = None
    /\ UNCHANGED <<nextRel, wantCfg, cancels, deleted>>

\* The environment is deleted. Cancelled is a terminal of its own, with the cause
\* "deleted"; the served revision stays until the cells retire it.
Cancelled(f, i) == [f[i] EXCEPT !.state = "cancelled", !.cause = "deleted", !.folded = None]

\* The operations that wait end as cancelled.
CancelWaiting(f) == [i \in DOMAIN f |-> IF f[i].state = "pending" THEN Cancelled(f, i) ELSE f[i]]

\* The operation io in flight, or starting, ends as cancelled through the terminal
\* transition (delivery_finish_operation): the pending set P starts next, or with none
\* the live changes folded into io start as a set of their own. Gives the operations and
\* the operation that started, or None.
FinishCancelled(f, io, P) ==
    LET M == IF io = None THEN {} ELSE FoldedF(f, io)
        next == IF io = None THEN None
                ELSE IF P # None THEN P
                ELSE IF M # {} THEN CHOOSE m \in M : TRUE ELSE None
        f1 == [i \in DOMAIN f |->
                 IF i = io THEN Cancelled(f, i)
                 ELSE IF i \in M /\ i = next THEN [f[i] EXCEPT !.folded = None, !.rel = AtStart]
                 ELSE IF i \in M THEN [f[i] EXCEPT !.folded = next]
                 ELSE f[i]]
    IN [ops |-> IF next = None THEN f1 ELSE Start(f1, next), next |-> next]

\* delivery_record_deletion: it clears the pending pointer, cancels the operations that
\* wait, then ends the one in flight, whose terminal transition finds nothing to start.
\* The mutant ends the one in flight first and cancels what is still pending after.
Delete ==
    /\ AllowDelete /\ ~deleted
    /\ deleted' = TRUE
    /\ IF CancelPendingFirst
       THEN LET r == FinishCancelled(CancelWaiting(ops), inflight, None)
            IN /\ ops' = r.ops /\ inflight' = r.next
       ELSE LET r == FinishCancelled(ops, inflight, pending)
            IN /\ ops' = CancelWaiting(r.ops) /\ inflight' = r.next
    /\ pending' = None
    /\ UNCHANGED <<active, nextRel, wantCfg, failedRels, failedVals, cancels>>

Next ==
    \/ RequestDeploy \/ CancelPending \/ RenderStart \/ Delete
    \/ \E k \in Kinds : RequestConfig(k)
    \/ \E b \in Outcomes : Finish(b)

Spec == Init /\ [][Next]_vars /\ WF_vars(RenderStart \/ \E b \in Outcomes : Finish(b))
SafetySpec == Init /\ [][Next]_vars

TypeOK ==
    /\ inflight \in Ids \cup {None}
    /\ pending \in Ids \cup {None}
    /\ (inflight = None) => (pending = None)
    /\ \A i \in Ids : ops[i].state \in Terminal \cup {"pending", "starting", "in_flight"}
    /\ \A i \in Ids : (ops[i].state = "starting") => (i = inflight)
    /\ deleted \in BOOLEAN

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
\* A deletion cancels the changes that wait, so their values stay desired and unserved.
ServesTheNewest ==
    (inflight = None) =>
        /\ ~deleted => \A k \in Kinds : active.cfg[k] = wantCfg[k] \/ <<k, wantCfg[k]>> \in failedVals
        /\ active.rel = NewestSucceeded

\* A release reaches a cell, in flight or active, only as a deploy of it or after
\* a deploy of it succeeded.
ServesOnlyDeployedReleases ==
    LET proven(r) == r = 1 \/ \E i \in Ids : ops[i].kind = "deploy" /\ ops[i].rel = r /\ ops[i].state = "succeeded"
    IN /\ proven(active.rel)
       /\ ((inflight # None /\ IsConfig(ops, inflight) /\ ops[inflight].state = "in_flight") => proven(ops[inflight].rel))

\* The served release and values never go back.
NeverBack == [][active'.rel >= active.rel /\ \A k \in Kinds : active'.cfg[k] >= active.cfg[k]]_vars

\* 3. An operation ends once: a terminal state never changes.
OneTerminal ==
    [][\A i \in Ids : ops[i].state \in Terminal => ops'[i].state = ops[i].state]_vars

\* The revision in flight carries no change that waits outside its set: every
\* change outside it is newer than the value the revision renders.
RenderedOnlyItsSet ==
    (inflight # None /\ ops[inflight].state = "in_flight") =>
        \A m \in Ids : (IsConfig(ops, m) /\ Live(m) /\ m \notin MembersF(ops, inflight)) =>
            ops[m].val > ops[inflight].cfg[ops[m].kind]

\* A starting operation is rendered or fails.
StartingEnds ==
    \A i \in 1..(MaxReleases + 2 * MaxConfigs) :
        (i \in Ids /\ ops[i].state = "starting") ~> (i \in Ids /\ ops[i].state \in {"in_flight", "failed"})

\* 4. Once the deletion was recorded, no operation is in flight, starting or pending,
\* and none is folded into another: every one of them ended.
NothingOpenAfterDelete ==
    deleted => (inflight = None /\ pending = None /\ \A i \in Ids : ~Live(i))

\* Every operation ends.
EveryOperationEnds ==
    \A i \in 1..(MaxReleases + 2 * MaxConfigs) : (i \in Ids) ~> (i \in Ids /\ ops[i].state \in Terminal)
=============================================================================
