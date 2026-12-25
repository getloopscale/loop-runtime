------------------------- MODULE PendingConfiguration -------------------------
(*
 The operations one environment is asked for while another runs (#1628, plan
 section 3.1 and B24): a deploy carries a new release, a configuration change
 (domain, scale, pause, resume) carries a new configuration and no release. One
 operation is in flight at a time, and at most one waits as pending
 (delivery_request_operation, 000113). A promote and a rollback are deploys here:
 they carry a release.

 A revision's snapshot is the whole intent: a release and a configuration. The
 rules this module checks:
   - a deploy is rendered with the environment's current configuration;
   - a newer deploy supersedes a pending deploy; a pending configuration change,
     and the changes folded into a superseded deploy, fold into the newer deploy,
     whose snapshot already holds their configuration. Superseding the pending
     configuration change instead loses it when the newer deploy fails;
   - a configuration change with a deploy pending folds into it: it keeps its own
     operation (folded_into_operation_id names the deploy), the deploy keeps its
     operation and kind, and the deploy's snapshot takes the new configuration;
   - a configuration change with a configuration pending supersedes it;
   - a configuration operation takes its release when it starts, from the active
     revision: a release that did not reach ACTIVE is never served by a change of
     configuration;
   - a deploy that succeeds ends the operations folded into it, with the same
     transition. A deploy that fails does not fail them: the newest folded one
     starts with the active release (or, when another operation waits, the
     waiting one takes them), so their configuration still reaches the
     environment.

 Abstraction. A release and a configuration are numbers that grow with each
 request, so newer means larger. A deploy may fail (a release that never gets
 healthy); a configuration operation runs a release that already served, and
 succeeds. Cancellation (section 4.7) is not modelled.

 Mutants, one guard removed each:
   - FoldIntoDeploy = FALSE: a configuration change supersedes the pending deploy;
   - FoldIntoNewDeploy = FALSE: a deploy supersedes the pending configuration
     change;
   - RenderAtStart = FALSE: a pending configuration change takes the release of
     the operation in flight when it is asked for;
   - Reconcile = FALSE: the operations folded into a deploy that fails fail with it.
*)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxReleases,     \* releases, the one active at the start included
    MaxConfigs,      \* configurations, the one active at the start included
    FoldIntoDeploy,
    FoldIntoNewDeploy,
    RenderAtStart,
    Reconcile

None == 0
AtStart == 0          \* the release of a configuration operation that has not started
Terminal == {"succeeded", "failed", "superseded"}

VARIABLES
    ops,             \* operation ID -> [kind, rel, cfg, state, by, folded]
    inflight,        \* the operation in flight, or None
    pending,         \* the operation that waits, or None
    active,          \* the active revision's [rel, cfg]
    wantRel,         \* the newest release asked for
    wantCfg,         \* the newest configuration asked for
    failedRels       \* the releases whose deploy failed

vars == <<ops, inflight, pending, active, wantRel, wantCfg, failedRels>>

Ids == DOMAIN ops
NextId == Cardinality(Ids) + 1

Op(kind, rel, cfg) == [kind |-> kind, rel |-> rel, cfg |-> cfg, state |-> "pending", by |-> None, folded |-> None]

FoldedInto(d) == {i \in Ids : ops[i].folded = d /\ ops[i].state \notin Terminal}

Init ==
    /\ ops = [i \in {} |-> None]
    /\ inflight = None /\ pending = None
    /\ active = [rel |-> 1, cfg |-> 1]
    /\ wantRel = 1 /\ wantCfg = 1
    /\ failedRels = {}

\* Records op under the next ID: it starts when nothing runs, else it waits as the
\* pending operation and the one that waited is superseded. Operations folded into
\* a superseded deploy fold into a newer deploy, or are superseded by a newer
\* configuration change.
Request(op) ==
    LET id == NextId
        o == IF inflight = None /\ op.rel = AtStart THEN [op EXCEPT !.rel = active.rel] ELSE op
        add == [i \in Ids \cup {id} |-> IF i = id THEN o ELSE ops[i]]
    IN IF inflight = None
       THEN /\ ops' = [add EXCEPT ![id].state = "in_flight"]
            /\ inflight' = id /\ pending' = None
       ELSE /\ ops' = [i \in DOMAIN add |->
                         IF pending # None /\ i = pending /\ op.kind = "deploy" /\ add[i].kind = "config" /\ FoldIntoNewDeploy
                         THEN [add[i] EXCEPT !.folded = id]
                         ELSE IF pending # None /\ (i = pending \/ (i \in FoldedInto(pending) /\ op.kind = "config"))
                         THEN [add[i] EXCEPT !.state = "superseded", !.by = id]
                         ELSE IF pending # None /\ i \in FoldedInto(pending)
                         THEN [add[i] EXCEPT !.folded = id]
                         ELSE add[i]]
            /\ pending' = id /\ inflight' = inflight

RequestDeploy ==
    /\ wantRel < MaxReleases
    /\ wantRel' = wantRel + 1
    /\ Request(Op("deploy", wantRel + 1, wantCfg))
    /\ UNCHANGED <<active, wantCfg, failedRels>>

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
             ELSE Request(Op("config", rel, c))
    /\ UNCHANGED <<active, wantRel, failedRels>>

\* The operation in flight ends.
Finish(ok) ==
    /\ inflight # None
    /\ ok \/ ops[inflight].kind = "deploy"
    /\ LET o == ops[inflight]
           folded == FoldedInto(inflight)
           now == IF ok THEN [rel |-> o.rel, cfg |-> o.cfg] ELSE active
           newest == IF folded = {} THEN None ELSE CHOOSE i \in folded : \A j \in folded : ops[j].cfg <= ops[i].cfg
           \* What starts next: the pending operation, else the newest folded one of a
           \* deploy that failed.
           next == IF pending # None THEN pending
                   ELSE IF ~ok /\ Reconcile THEN newest ELSE None
           taker == IF next # None /\ ops[next].kind = "deploy" THEN next ELSE None
           ended(i) ==
             IF i = inflight THEN [ops[i] EXCEPT !.state = IF ok THEN "succeeded" ELSE "failed"]
             ELSE IF i \in folded /\ ok THEN [ops[i] EXCEPT !.state = "succeeded"]
             ELSE IF i \in folded /\ ~Reconcile THEN [ops[i] EXCEPT !.state = "failed"]
             ELSE IF i \in folded /\ i = next THEN [ops[i] EXCEPT !.folded = None]
             ELSE IF i \in folded /\ taker # None THEN [ops[i] EXCEPT !.folded = taker]
             ELSE IF i \in folded THEN [ops[i] EXCEPT !.state = "superseded", !.by = next]
             ELSE ops[i]
           e == [i \in Ids |-> ended(i)]
           started == IF next = None THEN e
                      ELSE [e EXCEPT ![next].state = "in_flight",
                                     ![next].rel = IF e[next].rel = AtStart THEN now.rel ELSE e[next].rel]
       IN /\ active' = now
          /\ failedRels' = IF ok THEN failedRels ELSE failedRels \cup {o.rel}
          /\ ops' = [i \in Ids |-> IF started[i].folded = next /\ next # None /\ i # next
                                   THEN [started[i] EXCEPT !.state = "in_flight"] ELSE started[i]]
          /\ inflight' = next /\ pending' = None
    /\ UNCHANGED <<wantRel, wantCfg>>

Next == RequestDeploy \/ RequestConfig \/ Finish(TRUE) \/ Finish(FALSE)

Spec == Init /\ [][Next]_vars /\ WF_vars(Finish(TRUE) \/ Finish(FALSE))
SafetySpec == Init /\ [][Next]_vars

TypeOK ==
    /\ inflight \in Ids \cup {None}
    /\ pending \in Ids \cup {None}
    /\ (inflight = None) => (pending = None)
    /\ \A i \in Ids : ops[i].state \in Terminal \cup {"pending", "in_flight"}

\* 1. A deploy that was asked for ends on its own terminal: it runs, or a newer
\* deploy replaces it. A configuration change never drops it.
NoDeployLost ==
    \A i \in Ids : (ops[i].kind = "deploy" /\ ops[i].state = "superseded") => ops[ops[i].by].kind = "deploy"

\* A configuration change is superseded only by an operation that carries a
\* configuration at least as new.
NoConfigLost ==
    \A i \in Ids : (ops[i].kind = "config" /\ ops[i].state = "superseded") => ops[ops[i].by].cfg >= ops[i].cfg

\* 2. With nothing running, the environment serves the newest configuration, and
\* the newest release unless that release failed.
ServesTheNewest ==
    (inflight = None) =>
        /\ active.cfg = wantCfg
        /\ (active.rel = wantRel \/ wantRel \in failedRels)

\* A release is served only after a deploy of it succeeded.
ServesOnlyDeployedReleases ==
    active.rel = 1 \/ \E i \in Ids : ops[i].kind = "deploy" /\ ops[i].rel = active.rel /\ ops[i].state = "succeeded"

\* 3. An operation ends once: a terminal state never changes.
OneTerminal ==
    [][\A i \in Ids : ops[i].state \in Terminal => ops'[i].state = ops[i].state]_vars

\* Every operation ends.
EveryOperationEnds ==
    \A i \in 1..(MaxReleases + MaxConfigs) : (i \in Ids) ~> (i \in Ids /\ ops[i].state \in Terminal)
=============================================================================
