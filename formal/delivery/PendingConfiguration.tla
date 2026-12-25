------------------------- MODULE PendingConfiguration -------------------------
(*
 The operations one environment is asked for while another runs (#1628, plan
 section 3.1 and B24): a deploy carries a new release, a configuration change
 (domain, scale, pause, resume) carries a new configuration and no release. One
 operation is in flight at a time, and at most one waits as pending
 (delivery_request_operation, 000113). A promote and a roll forward are deploys
 here: they carry a newer release.

 A revision's snapshot is the whole intent: a release and the environment's
 desired configuration, which is cumulative (a scale asked after a domain keeps
 the domain). The rules this module checks:
   - the API renders a deploy's snapshot before it asks for the operation, outside
     the environment's lock. The request names the configuration version it
     rendered, and the database refuses it when the desired configuration moved
     since (the API renders again);
   - a newer deploy supersedes a pending deploy;
   - a configuration change with a deploy pending folds into it: it keeps its own
     operation (folded_into_operation_id names the deploy), the deploy keeps its
     operation and kind, and the deploy's snapshot takes the new configuration;
   - a newer deploy folds the pending configuration change, and the changes
     folded into the deploy it supersedes, the same way. Superseding the pending
     change instead loses it when the newer deploy fails;
   - a configuration change with a configuration change pending supersedes it:
     its snapshot holds the older change, so the two share one fate. A refused
     scale takes a domain asked before it down with it, and both stay desired;
   - a configuration operation takes its release when it starts, from the active
     revision: a release that did not reach ACTIVE never reaches a cell through a
     change of configuration;
   - a deploy that succeeds ends the operations folded into it with the same
     transition. A deploy that fails does not fail them: the operation that waits
     takes them (a deploy folds them, a configuration change supersedes them), and
     with none waiting the newest of them starts with the active release, the
     others superseded by it;
   - a pending deploy that is cancelled hands its folded changes on: the newest
     becomes the pending operation. A configuration change is not cancelled on its
     own: a newer change replaces it, and the database refuses to cancel one;
   - a configuration operation may fail (a domain or scale the cell refuses). The
     desired configuration stays what was asked for, so a later deploy carries it;
     the database does not retry a failed change.

 Declared consequence: a configuration folded into a deploy shares its fate. A
 configuration the cell refuses makes the deploy it rides on fail, and that deploy
 reports the failure; the change then starts alone on the active release and ends
 on its own terminal.

 Abstraction. Releases and configurations are numbers that grow with each
 request, so newer means larger, and an ACTIVE release exists from the start.
 Outside this module, each with the rule the migration follows:
   - a rollback to an earlier release: NeverBack and ServesTheNewest compare
     release numbers and do not hold for it;
   - the repetition of a request under the same operation ID: the replay lookup
     runs before the configuration version check, so a repeated deploy answers
     replayed after a later change;
   - the cancellation of an operation in flight (section 4.7, compensation): its
     folded changes are handed on as on a failure;
   - an environment with no ACTIVE release: a configuration change with nothing
     to start on stays desired and its operation waits for the next deploy, which
     folds it.

 Mutants, one guard removed each:
   - FoldIntoDeploy = FALSE: a configuration change supersedes the pending deploy;
   - FoldIntoNewDeploy = FALSE: a deploy supersedes the pending configuration change;
   - RenderAtStart = FALSE: a pending configuration change takes the release of
     the operation in flight when it is asked for;
   - Reconcile = FALSE: the changes folded into a deploy that fails fail with it;
   - CheckVersion = FALSE: a deploy rendered before a configuration change is
     admitted after it.
*)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxReleases,     \* releases, the one active at the start included
    MaxConfigs,      \* configurations, the one active at the start included
    MaxCancels,      \* cancellations of a pending deploy
    FoldIntoDeploy,
    FoldIntoNewDeploy,
    RenderAtStart,
    Reconcile,
    CheckVersion

None == 0
AtStart == 0          \* the release of a configuration operation that has not started
NoRender == [rel |-> 0, cfg |-> 0]
Terminal == {"succeeded", "failed", "superseded", "cancelled"}

VARIABLES
    ops,             \* operation ID -> [kind, rel, cfg, state, by, folded]
    inflight,        \* the operation in flight, or None
    pending,         \* the operation that waits, or None
    active,          \* the active revision's [rel, cfg]
    nextRel,         \* the newest release built
    wantCfg,         \* the environment's desired configuration
    render,          \* a deploy snapshot rendered and not asked for yet: [rel, cfg], or NoRender
    failedRels,      \* releases whose deploy failed
    failedCfgs,      \* configurations whose own operation failed
    cancels

vars == <<ops, inflight, pending, active, nextRel, wantCfg, render, failedRels, failedCfgs, cancels>>

Ids == DOMAIN ops
NextId == Cardinality(Ids) + 1

Op(kind, rel, cfg) == [kind |-> kind, rel |-> rel, cfg |-> cfg, state |-> "pending", by |-> None, folded |-> None]

Live(i) == ops[i].state \notin Terminal
FoldedInto(d) == {i \in Ids : ops[i].folded = d /\ Live(i)}
Newest(S) == CHOOSE i \in S : \A j \in S : ops[j].cfg <= ops[i].cfg

Init ==
    /\ ops = [i \in {} |-> None]
    /\ inflight = None /\ pending = None
    /\ active = [rel |-> 1, cfg |-> 1]
    /\ nextRel = 1 /\ wantCfg = 1
    /\ render = NoRender
    /\ failedRels = {} /\ failedCfgs = {}
    /\ cancels = 0

\* new, of kind newKind, replaces the pending operation p: what becomes of p and of
\* each change folded into p.
Handoff(i, p, new, newKind) ==
    IF i = p /\ ops[i].kind = "config" /\ newKind = "deploy" /\ FoldIntoNewDeploy
    THEN [ops[i] EXCEPT !.folded = new]
    ELSE IF i = p
    THEN [ops[i] EXCEPT !.state = "superseded", !.by = new]
    ELSE IF ops[i].folded = p /\ Live(i) /\ newKind = "deploy"
    THEN [ops[i] EXCEPT !.folded = new]
    ELSE IF ops[i].folded = p /\ Live(i)
    THEN [ops[i] EXCEPT !.state = "superseded", !.by = new, !.folded = None]
    ELSE ops[i]

\* Records op under the next ID: it starts when nothing runs, else it replaces the
\* pending operation.
Enqueue(op) ==
    LET id == NextId
        o == IF inflight = None /\ op.rel = AtStart THEN [op EXCEPT !.rel = active.rel] ELSE op
    IN IF inflight = None
       THEN /\ ops' = [i \in Ids \cup {id} |-> IF i = id THEN [o EXCEPT !.state = "in_flight"] ELSE ops[i]]
            /\ inflight' = id /\ pending' = None
       ELSE /\ ops' = [i \in Ids \cup {id} |->
                         IF i = id THEN o
                         ELSE IF pending = None THEN ops[i]
                         ELSE Handoff(i, pending, id, op.kind)]
            /\ pending' = id /\ inflight' = inflight

\* The API renders a deploy of a new release with the desired configuration it reads.
RenderDeploy ==
    /\ render = NoRender /\ nextRel < MaxReleases
    /\ nextRel' = nextRel + 1
    /\ render' = [rel |-> nextRel + 1, cfg |-> wantCfg]
    /\ UNCHANGED <<ops, inflight, pending, active, wantCfg, failedRels, failedCfgs, cancels>>

\* The request, refused when the desired configuration moved since the render.
RequestDeploy ==
    /\ render # NoRender
    /\ render' = NoRender
    /\ IF CheckVersion /\ render.cfg # wantCfg
       THEN UNCHANGED <<ops, inflight, pending>>
       ELSE Enqueue(Op("deploy", render.rel, render.cfg))
    /\ UNCHANGED <<active, nextRel, wantCfg, failedRels, failedCfgs, cancels>>

RequestConfig ==
    /\ wantCfg < MaxConfigs
    /\ LET c == wantCfg + 1
           rel == IF inflight # None /\ ~RenderAtStart THEN ops[inflight].rel ELSE AtStart
       IN /\ wantCfg' = c
          /\ IF pending # None /\ ops[pending].kind = "deploy" /\ FoldIntoDeploy
             THEN LET id == NextId IN
                  /\ ops' = [i \in Ids \cup {id} |->
                               IF i = id THEN [Op("config", AtStart, c) EXCEPT !.folded = pending]
                               ELSE IF i = pending THEN [ops[i] EXCEPT !.cfg = c]
                               ELSE ops[i]]
                  /\ UNCHANGED <<inflight, pending>>
             ELSE Enqueue(Op("config", rel, c))
    /\ UNCHANGED <<active, nextRel, render, failedRels, failedCfgs, cancels>>

\* The user cancels the pending deploy. Its folded changes stay: the newest waits
\* in its place, with its release taken at start.
CancelPending ==
    /\ cancels < MaxCancels
    /\ pending # None /\ ops[pending].kind = "deploy"
    /\ LET folded == FoldedInto(pending)
           heir == IF folded = {} THEN None ELSE Newest(folded)
       IN /\ ops' = [i \in Ids |->
                       IF i = pending THEN [ops[i] EXCEPT !.state = "cancelled"]
                       ELSE IF i = heir THEN [ops[i] EXCEPT !.folded = None, !.rel = AtStart]
                       ELSE IF i \in folded THEN [ops[i] EXCEPT !.state = "superseded", !.by = heir, !.folded = None]
                       ELSE ops[i]]
          /\ pending' = heir
    /\ cancels' = cancels + 1
    /\ UNCHANGED <<inflight, active, nextRel, wantCfg, render, failedRels, failedCfgs>>

\* The operation in flight ends.
Finish(ok) ==
    /\ inflight # None
    /\ LET o == ops[inflight]
           folded == FoldedInto(inflight)
           now == IF ok THEN [rel |-> o.rel, cfg |-> o.cfg] ELSE active
           \* What starts next: the pending operation, else the newest change
           \* folded into a deploy that failed.
           next == IF pending # None THEN pending
                   ELSE IF ~ok /\ Reconcile /\ folded # {} THEN Newest(folded) ELSE None
           ended(i) ==
             IF i = inflight THEN [ops[i] EXCEPT !.state = IF ok THEN "succeeded" ELSE "failed"]
             ELSE IF i \notin folded THEN ops[i]
             ELSE IF ok THEN [ops[i] EXCEPT !.state = "succeeded"]
             ELSE IF ~Reconcile THEN [ops[i] EXCEPT !.state = "failed"]
             ELSE IF i = next THEN [ops[i] EXCEPT !.folded = None, !.rel = AtStart]
             ELSE IF ops[next].kind = "deploy" THEN [ops[i] EXCEPT !.folded = next]
             ELSE [ops[i] EXCEPT !.state = "superseded", !.by = next, !.folded = None]
           e == [i \in Ids |-> ended(i)]
       IN /\ active' = now
          /\ failedRels' = IF ~ok /\ o.kind = "deploy" THEN failedRels \cup {o.rel} ELSE failedRels
          /\ failedCfgs' = IF ~ok /\ o.kind = "config" THEN failedCfgs \cup {o.cfg} ELSE failedCfgs
          /\ ops' = IF next = None THEN e
                    ELSE [e EXCEPT ![next].state = "in_flight",
                                   ![next].rel = IF e[next].rel = AtStart THEN now.rel ELSE e[next].rel]
          /\ inflight' = next /\ pending' = None
    /\ UNCHANGED <<nextRel, wantCfg, render, cancels>>

Next == RenderDeploy \/ RequestDeploy \/ RequestConfig \/ CancelPending \/ Finish(TRUE) \/ Finish(FALSE)

Spec == Init /\ [][Next]_vars /\ WF_vars(Finish(TRUE) \/ Finish(FALSE))
SafetySpec == Init /\ [][Next]_vars

TypeOK ==
    /\ inflight \in Ids \cup {None}
    /\ pending \in Ids \cup {None}
    /\ (inflight = None) => (pending = None)
    /\ \A i \in Ids : ops[i].state \in Terminal \cup {"pending", "in_flight"}

\* Every operation that has not ended is in flight, pending, or folded into one of
\* those: none is orphaned.
NoOrphan ==
    \A i \in Ids : Live(i) =>
        \/ i = inflight \/ i = pending
        \/ (ops[i].folded # None /\ ops[i].folded \in {inflight, pending})

\* 1. A deploy that was asked for ends on its own terminal: it runs, a newer
\* deploy replaces it, or the user cancels it. A configuration change never drops it.
NoDeployLost ==
    \A i \in Ids : (ops[i].kind = "deploy" /\ ops[i].state = "superseded") => ops[ops[i].by].kind = "deploy"

\* A configuration change that succeeded is served: the active configuration is it
\* or newer.
SucceededIsServed ==
    \A i \in Ids : (ops[i].kind = "config" /\ ops[i].state = "succeeded") => active.cfg >= ops[i].cfg

NewestSucceeded ==
    LET ok == {ops[i].rel : i \in {j \in Ids : ops[j].kind = "deploy" /\ ops[j].state = "succeeded"}}
    IN IF ok = {} THEN 1 ELSE CHOOSE r \in ok : \A s \in ok : s <= r

\* 2. With nothing running, the environment serves the desired configuration
\* unless its own operation failed, and the newest release that succeeded.
ServesTheNewest ==
    (inflight = None) =>
        /\ (active.cfg = wantCfg \/ wantCfg \in failedCfgs)
        /\ active.rel = NewestSucceeded

\* A release reaches a cell, in flight or active, only as a deploy of it or after
\* a deploy of it succeeded.
ServesOnlyDeployedReleases ==
    LET proven(r) == r = 1 \/ \E i \in Ids : ops[i].kind = "deploy" /\ ops[i].rel = r /\ ops[i].state = "succeeded"
    IN /\ proven(active.rel)
       /\ ((inflight # None /\ ops[inflight].kind = "config") => proven(ops[inflight].rel))

\* The served release and configuration never go back.
NeverBack == [][active'.rel >= active.rel /\ active'.cfg >= active.cfg]_vars

\* 3. An operation ends once: a terminal state never changes.
OneTerminal ==
    [][\A i \in Ids : ops[i].state \in Terminal => ops'[i].state = ops[i].state]_vars

\* Every operation ends.
EveryOperationEnds ==
    \A i \in 1..(MaxReleases + MaxConfigs) : (i \in Ids) ~> (i \in Ids /\ ops[i].state \in Terminal)
=============================================================================
