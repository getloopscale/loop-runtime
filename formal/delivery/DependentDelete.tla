--------------------------- MODULE DependentDelete ---------------------------
(***************************************************************************)
(* The fenced DELETE of a root's dependent (#1710), and the passes and the *)
(* restore that use it on a root a candidate shares with the confirmed     *)
(* revision.                                                               *)
(*                                                                         *)
(* A DELETE names no field manager, so the admission cannot fence it on a  *)
(* leader generation. The decision is fenced instead: the leader puts the *)
(* UID on the barrier record by a conditional update that checks the      *)
(* generation (barrier.Store.Condemn), then sends the DELETE on the UID    *)
(* and resourceVersion of the read it checked the owner on. No apply keeps *)
(* a condemned UID (barrier.ErrCondemned), and the UID leaves the record   *)
(* only once a listing shows it gone (Writer.FinishCondemned).             *)
(*                                                                         *)
(* Actors: two leaders (generations 1 and 2, the second takes over once),  *)
(* the API server (storage with UID and resourceVersion preconditions; a   *)
(* DELETE whose answer is lost may land at any later time), KEDA and the   *)
(* HPA it derives from the ScaledObject, the garbage collector, the two    *)
(* routers, another actor that creates an object under the name or takes  *)
(* the object over, the core, which may give the candidate up, and an     *)
(* operator from before condemnations, which may lead for a while between *)
(* the two leaders (a rollback) and ignores the condemned keys.           *)
(*                                                                         *)
(* The confirmed revision C scales its server with a ScaledObject ("so")   *)
(* and routes its host through route rO. The candidate K runs fixed        *)
(* replicas (no ScaledObject, replicas 2) and routes through rN. Both live *)
(* under roots C and K share, so K's pass deletes C's ScaledObject, holds *)
(* C's route object (it goes with its root, whose retirement waits for the *)
(* routers), and the restore of C, when the core gives K up, deletes rN    *)
(* and puts a ScaledObject back.                                           *)
(*                                                                         *)
(* K's replicas on the shared root are above zero. A K that moves the    *)
(* server to zero writes its minimum only once the routers serve the      *)
(* interceptor: GMinAfterRoute of ApplyDesign.tla, not this model.        *)
(*                                                                         *)
(* Each guard constant is one guarantee; TRUE is the design, and a         *)
(* configuration with one guard FALSE must violate the property it         *)
(* protects.                                                               *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxUid,             \* bound on object incarnations under the name "so"
    MaxRv,              \* bound on resourceVersions of one incarnation
    MaxForeign,         \* bound on the other actor's writes
    GCondemnRecord,     \* the UID goes on record before the DELETE is sent
    GCondemnGen,        \* ... by an update that checks the leader generation
    GPrecondition,      \* the DELETE carries the resourceVersion of the read
    GOwnerCheck,        \* the read names the root as the object's controller
    GApplyRefuses,      \* no apply keeps a condemned UID (barrier.Expect of the live UID)
    GFinishFirst,       \* a pass or a restore writes nothing while a condemned UID is left
    GForeground,        \* the ScaledObject goes in the foreground, after its HPA
    GNoCertifyOnPrune,  \* a pass that deleted anything does not certify
    GApplyBeforePrune,  \* a pass prunes after it applied its own objects
    GHoldRouterObjects, \* a pass holds the route object it does not declare
    GPruneBeforeAbandon, \* the restore abandons only once K's objects are gone
    GReleaseAfterRollback, \* a takeover after an operator from before condemnations releases them
    GWaitUnderWay,      \* ... but for one whose deletion is under way, which it still waits for
    GFinishCurrent      \* only the current generation finishes a condemnation

Leaders == {1, 2}
Routes == {"rO", "rN"}
NoSo == [ex |-> FALSE, uid |-> 0, own |-> "none", rv |-> 0, term |-> FALSE]

VARIABLES
    gen,      \* the record's generation
    mode,     \* "cand": K is in flight; "restore": the core gave it up; "done": abandoned
    cert,     \* K is certified
    so,       \* the object under the name of C's ScaledObject
    hpa,      \* the HPA KEDA derived from it exists
    rep,      \* the replicas of the shared Deployment
    routes,   \* the routes that exist
    srv,      \* the routes the routers serve
    cond,     \* condemned UIDs on record
    dels,     \* DELETE requests sent and not landed: [uid, rv] (rv 0: no precondition)
    pcP,      \* per leader, its step in a pass of K
    pcR,      \* per leader, its step in the restore of C
    pruned,   \* per leader, its pass deleted something
    nextUid,
    foreign,  \* writes of the other actor so far
    kept,     \* ghost: UIDs an apply of a revision that declares the ScaledObject kept or created
    fl,       \* ghost flags of violations
    old       \* an operator from before condemnations leads, between leaders 1 and 2

vars == <<gen, mode, cert, so, hpa, rep, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, foreign, kept, fl, old>>

Init ==
    /\ gen = 1 /\ mode = "cand" /\ cert = FALSE
    /\ so = [ex |-> TRUE, uid |-> 1, own |-> "root", rv |-> 1, term |-> FALSE]
    /\ hpa = TRUE /\ rep = 0
    /\ routes = {"rO"} /\ srv = {"rO"}
    /\ cond = {} /\ dels = {}
    /\ pcP = [l \in Leaders |-> "start"] /\ pcR = [l \in Leaders |-> "start"] /\ pruned = [l \in Leaders |-> FALSE]
    /\ nextUid = 2 /\ foreign = 0 /\ kept = {}
    /\ fl = [foreignHit |-> FALSE, liveDel |-> FALSE]
    /\ old = FALSE

\* A leader acts while it believes it leads: the first always (it may be stale), the
\* second from its takeover. Its writes of objects pass the barrier only for the
\* current generation; its DELETEs are not fenced at admission.
Running(l) == l = 1 \/ gen = 2
Admitted(l) == gen = l /\ ~old

\* The ScaledObject is the root's dependent and can be deleted.
OurSo == so.ex /\ so.own = "root"

Bump(o) == [o EXCEPT !.rv = o.rv + 1]

----------------------------------------------------------------------------
\* The environment.

\* A takeover by leader 2. After an operator from before condemnations led, the condemnations
\* on record are untrusted (GReleaseAfterRollback, barrier.Store.Advance): that operator may
\* have kept the object for its revision, so none takes its DELETE again, and one whose
\* deletion is under way is still waited for (GWaitUnderWay). No DELETE lands in between in
\* the model (OldLeader), so releasing the others here is releasing them at the finish.
Takeover ==
    /\ gen = 1 /\ gen' = 2 /\ old' = FALSE
    /\ cond' = IF old /\ GReleaseAfterRollback
                 THEN {u \in cond : GWaitUnderWay /\ so.ex /\ so.uid = u /\ so.term}
                 ELSE cond
    /\ UNCHANGED <<mode, cert, so, hpa, rep, routes, srv, dels, pcP, pcR, pruned, nextUid, foreign, kept, fl>>

\* A rollback: an operator from before condemnations leads for a while, between leaders 1 and
\* 2, during the restore of C. It applies C's ScaledObject whatever the record condemns, and
\* finishes no deletion. The model holds no DELETE in flight across it: one that lands on an
\* object that operator kept, unchanged, is beyond any later leader.
OldLeader ==
    /\ gen = 1 /\ ~old /\ mode = "restore" /\ dels = {}
    /\ old' = TRUE
    /\ kept' = IF OurSo /\ ~so.term THEN kept \cup {so.uid} ELSE kept
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, foreign, fl>>

CoreAbandon ==
    /\ mode = "cand" /\ ~cert
    /\ mode' = "restore"
    /\ UNCHANGED <<gen, cert, so, hpa, rep, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, foreign, kept, fl, old>>

\* KEDA derives the HPA from a live ScaledObject of ours and updates its status.
KedaHpa ==
    /\ OurSo /\ ~so.term /\ ~hpa /\ hpa' = TRUE
    /\ UNCHANGED <<gen, mode, cert, so, rep, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, foreign, kept, fl, old>>

KedaStatus ==
    /\ OurSo /\ ~so.term /\ so.rv < MaxRv /\ so' = Bump(so)
    /\ UNCHANGED <<gen, mode, cert, hpa, rep, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, foreign, kept, fl, old>>

\* The HPA sets the replicas: to zero when idle, back up on load.
HpaScale ==
    /\ hpa /\ \E n \in {0, 2} : rep' = n
    /\ UNCHANGED <<gen, mode, cert, so, hpa, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, foreign, kept, fl, old>>

\* The garbage collector removes the HPA once its ScaledObject is gone or going, and a
\* ScaledObject deleted in the foreground once its HPA is gone.
CollectHpa ==
    /\ hpa /\ (~OurSo \/ so.term) /\ hpa' = FALSE
    /\ UNCHANGED <<gen, mode, cert, so, rep, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, foreign, kept, fl, old>>

FinishForeground ==
    /\ so.ex /\ so.term /\ ~hpa /\ so' = NoSo
    /\ fl' = [fl EXCEPT !.liveDel = @ \/ so.uid \in kept]
    /\ UNCHANGED <<gen, mode, cert, hpa, rep, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, foreign, kept, old>>

\* The routers install the routes that exist, each on its own time.
RoutersSync ==
    /\ srv # routes /\ srv' = routes
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, routes, cond, dels, pcP, pcR, pruned, nextUid, foreign, kept, fl, old>>

\* Another actor creates an object under the free name, or takes ours over.
ForeignCreate ==
    /\ ~so.ex /\ foreign < MaxForeign /\ nextUid <= MaxUid
    /\ so' = [ex |-> TRUE, uid |-> nextUid, own |-> "foreign", rv |-> 1, term |-> FALSE]
    /\ nextUid' = nextUid + 1 /\ foreign' = foreign + 1
    /\ UNCHANGED <<gen, mode, cert, hpa, rep, routes, srv, cond, dels, pcP, pcR, pruned, kept, fl, old>>

ForeignAdopt ==
    /\ OurSo /\ ~so.term /\ foreign < MaxForeign /\ so.rv < MaxRv
    /\ so' = [Bump(so) EXCEPT !.own = "foreign"] /\ foreign' = foreign + 1
    /\ UNCHANGED <<gen, mode, cert, hpa, rep, routes, srv, cond, dels, pcP, pcR, pruned, nextUid, kept, fl, old>>

\* A DELETE lands, at any time after it was sent: on its UID, and on its resourceVersion
\* when it carries one. In the foreground the object stays, terminating, until its HPA is
\* gone. A DELETE whose preconditions fail stores nothing.
Land(d) ==
    /\ d \in dels /\ dels' = dels \ {d}
    /\ IF so.ex /\ ~so.term /\ so.uid = d.uid /\ (d.rv = 0 \/ d.rv = so.rv)
         THEN /\ so' = IF GForeground /\ hpa THEN [Bump(so) EXCEPT !.term = TRUE] ELSE NoSo
              /\ fl' = [fl EXCEPT !.foreignHit = @ \/ so.own = "foreign",
                                  !.liveDel = @ \/ so.uid \in kept]
         ELSE UNCHANGED <<so, fl>>
    /\ UNCHANGED <<gen, mode, cert, hpa, rep, routes, srv, cond, pcP, pcR, pruned, nextUid, foreign, kept, old>>

----------------------------------------------------------------------------
\* The fenced DELETE (barrier.Writer.Delete).

\* The decision is taken on a read of the object; GOwnerCheck is the check that it names the
\* root as its controller.
Deletable == so.ex /\ ~so.term /\ (so.own = "root" \/ ~GOwnerCheck) /\ so.uid \notin cond

\* Condemn and send: the record's update refuses another generation (GCondemnGen), and the
\* DELETE follows only once the record holds the UID.
CondemnAndSend(l) ==
    /\ Deletable
    /\ GCondemnGen => Admitted(l)
    /\ cond' = IF GCondemnRecord THEN cond \cup {so.uid} ELSE cond
    /\ dels' = dels \cup {[uid |-> so.uid, rv |-> IF GPrecondition THEN so.rv ELSE 0]}

\* FinishCondemned: a condemned UID a listing shows gone leaves the record; one still there,
\* not terminating, takes its DELETE again on the read of the listing, if it still names the
\* root, and one another owner took over is released: no DELETE of a read before can land on
\* it, and no apply keeps it. Only the current generation runs it (GFinishCurrent): the
\* leader after a stale one may be an operator from before condemnations that kept the object.
Finish(l) ==
    /\ Running(l) /\ cond # {} /\ (GFinishCurrent => Admitted(l))
    /\ \E u \in cond :
         IF so.ex /\ so.uid = u /\ (so.own = "root" \/ ~GOwnerCheck)
           THEN /\ ~so.term
                /\ dels' = dels \cup {[uid |-> u, rv |-> IF GPrecondition THEN so.rv ELSE 0]}
                /\ UNCHANGED cond
           ELSE /\ cond' = cond \ {u} /\ UNCHANGED dels
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, routes, srv, pcP, pcR, pruned, nextUid, foreign, kept, fl, old>>

----------------------------------------------------------------------------
\* The pass of K, the candidate: apply, then prune, then certify (with GApplyBeforePrune
\* FALSE, prune first). A pass starts only with nothing condemned left (FinishCondemned).

PassStart(l) ==
    /\ Running(l) /\ mode = "cand" /\ pcP[l] = "start" /\ (GFinishFirst => cond = {})
    /\ pcP' = [pcP EXCEPT ![l] = IF GApplyBeforePrune THEN "apply" ELSE "prune"]
    /\ pruned' = [pruned EXCEPT ![l] = FALSE]
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, routes, srv, cond, dels, nextUid, foreign, kept, fl, pcR, old>>

\* K's objects: rN, and the Deployment with its replicas.
PassApply(l) ==
    /\ Running(l) /\ pcP[l] = "apply" /\ Admitted(l)
    /\ routes' = routes \cup {"rN"} /\ rep' = 2
    /\ pcP' = [pcP EXCEPT ![l] = IF GApplyBeforePrune THEN "prune" ELSE "cert"]
    /\ UNCHANGED <<gen, mode, cert, so, hpa, srv, cond, dels, pruned, nextUid, foreign, kept, fl, pcR, old>>

\* What K does not declare: C's ScaledObject, and C's route, which the pass holds
\* (GHoldRouterObjects): a router may still serve it, and K's routes are ones the probe
\* cannot prove (servedRoutes), so no pass could tell when the routers left it.
PassPruneRoute(l) ==
    /\ Running(l) /\ pcP[l] = "prune" /\ Admitted(l)
    /\ "rO" \in routes /\ ~GHoldRouterObjects
    /\ routes' = routes \ {"rO"} /\ pruned' = [pruned EXCEPT ![l] = TRUE]
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, srv, cond, dels, nextUid, foreign, kept, fl, pcR, pcP, old>>

PassPruneSo(l) ==
    /\ Running(l) /\ pcP[l] = "prune"
    /\ CondemnAndSend(l) /\ pruned' = [pruned EXCEPT ![l] = TRUE]
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, routes, srv, nextUid, foreign, kept, fl, pcR, pcP, old>>

\* The prune ends once nothing is left to delete. An object of ours still listed, terminating
\* or condemned, counts as pruned (pruneRoots counts every undeclared object it lists), so the
\* pass requeues while it is there.
PassPruned(l) ==
    /\ Running(l) /\ pcP[l] = "prune"
    /\ "rO" \notin routes \/ GHoldRouterObjects
    /\ ~Deletable
    /\ pruned' = [pruned EXCEPT ![l] = @ \/ OurSo]
    /\ pcP' = [pcP EXCEPT ![l] = IF GApplyBeforePrune THEN "cert" ELSE "apply"]
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, routes, srv, cond, dels, nextUid, foreign, kept, fl, pcR, old>>

\* The certification reads the health: two replicas, and the routers serving K's route. A
\* pass that deleted anything requeues instead (GNoCertifyOnPrune), and the next one applies
\* again.
PassCertify(l) ==
    /\ Running(l) /\ mode = "cand" /\ pcP[l] = "cert" /\ Admitted(l)
    /\ IF pruned[l] /\ GNoCertifyOnPrune
         THEN /\ pcP' = [pcP EXCEPT ![l] = "start"] /\ UNCHANGED cert
         ELSE /\ rep = 2 /\ "rN" \in srv
              /\ cert' = TRUE /\ pcP' = [pcP EXCEPT ![l] = "end"]
    /\ UNCHANGED <<gen, mode, so, hpa, rep, routes, srv, cond, dels, pruned, nextUid, foreign, kept, fl, pcR, old>>

\* A health read that does not pass requeues the pass.
PassRequeue(l) ==
    /\ Running(l) /\ pcP[l] = "cert" /\ ~(rep = 2 /\ "rN" \in srv)
    /\ pcP' = [pcP EXCEPT ![l] = "start"]
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, routes, srv, cond, dels, pruned, nextUid, foreign, kept, fl, pcR, old>>

----------------------------------------------------------------------------
\* The restore of C (Applier.Abandon): apply C's objects, prune K's, wait for them to go,
\* apply C's again, then abandon K.

\* C's ScaledObject: created when the name is free; an object of ours kept as it is, unless
\* its UID is condemned (GApplyRefuses); another owner's object stalls the restore.
ApplySo(l) ==
    \/ /\ ~so.ex /\ nextUid <= MaxUid
       /\ so' = [ex |-> TRUE, uid |-> nextUid, own |-> "root", rv |-> 1, term |-> FALSE]
       /\ nextUid' = nextUid + 1 /\ kept' = kept \cup {nextUid}
    \/ /\ OurSo /\ (GApplyRefuses => so.uid \notin cond)
       /\ kept' = kept \cup {so.uid}
       /\ UNCHANGED <<so, nextUid>>

RestoreStart(l) ==
    /\ Running(l) /\ mode = "restore" /\ pcP[l] \in {"start", "end"} /\ pcR[l] \in {"start", "again"} /\ (GFinishFirst => cond = {})
    /\ pcR' = [pcR EXCEPT ![l] = IF pcR[l] = "start" THEN "apply" ELSE "apply2"]
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, routes, srv, cond, dels, pruned, nextUid, foreign, kept, fl, pcP, old>>

RestoreApply(l) ==
    /\ Running(l) /\ mode = "restore" /\ pcP[l] \in {"start", "end"} /\ pcR[l] \in {"apply", "apply2"} /\ Admitted(l)
    /\ ApplySo(l) /\ routes' = routes \cup {"rO"}
    /\ pcR' = [pcR EXCEPT ![l] = IF pcR[l] = "apply2" THEN "abandon"
                                ELSE IF GPruneBeforeAbandon THEN "prune" ELSE "abandon"]
    /\ UNCHANGED <<gen, mode, cert, hpa, rep, srv, cond, dels, pruned, foreign, fl, pcP, old>>

RestorePrune(l) ==
    /\ Running(l) /\ mode = "restore" /\ pcP[l] \in {"start", "end"} /\ pcR[l] = "prune" /\ Admitted(l)
    \* No wait for the routers: C's route never went away (GHoldRouterObjects).
    /\ routes' = routes \ {"rN"}
    /\ pcR' = [pcR EXCEPT ![l] = "again"]
    /\ UNCHANGED <<gen, mode, cert, so, hpa, rep, srv, cond, dels, pruned, nextUid, foreign, kept, fl, pcP, old>>

Abandon(l) ==
    /\ Running(l) /\ mode = "restore" /\ pcP[l] \in {"start", "end"} /\ pcR[l] = "abandon" /\ Admitted(l)
    /\ mode' = "done" /\ pcR' = [pcR EXCEPT ![l] = "end"]
    /\ UNCHANGED <<gen, cert, so, hpa, rep, routes, srv, cond, dels, pruned, nextUid, foreign, kept, fl, pcP, old>>

----------------------------------------------------------------------------

Leader(l) ==
    \/ PassStart(l) \/ PassApply(l) \/ PassPruneRoute(l) \/ PassPruneSo(l) \/ PassPruned(l)
    \/ PassCertify(l) \/ PassRequeue(l) \/ Finish(l)
    \/ RestoreStart(l) \/ RestoreApply(l) \/ RestorePrune(l) \/ Abandon(l)

Next ==
    \/ Takeover \/ OldLeader \/ CoreAbandon \/ KedaHpa \/ KedaStatus \/ HpaScale \/ CollectHpa
    \/ FinishForeground \/ RoutersSync \/ ForeignCreate \/ ForeignAdopt
    \/ \E d \in dels : Land(d)
    \/ \E l \in Leaders : Leader(l)

Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------

TypeOK ==
    /\ old \in BOOLEAN /\ gen \in Leaders /\ mode \in {"cand", "restore", "done"} /\ cert \in BOOLEAN
    /\ so.ex \in BOOLEAN /\ so.own \in {"none", "root", "foreign"} /\ so.rv \in 0..(MaxRv + 1)
    /\ hpa \in BOOLEAN /\ rep \in {0, 2} /\ routes \subseteq Routes /\ srv \subseteq Routes
    /\ cond \subseteq 1..MaxUid /\ kept \subseteq 1..MaxUid

\* No DELETE of the operator ever removes an object another owner controls.
NoForeignMutation == ~fl.foreignHit

\* No DELETE removes an object an apply of a revision that declares it kept or created.
NoLiveChildDeleted == ~fl.liveDel

\* Once K is abandoned, nothing of K is left under the shared roots, and C's ScaledObject
\* runs again.
RestoreLeavesNoCandidateObject == mode = "done" => "rN" \notin routes

\* A certified K runs on its own replicas, with no autoscaler left that could change them.
\* Only where no other actor took the ScaledObject over: one that did keeps its HPA.
CertifiedHasCapacity == cert /\ foreign = 0 => rep = 2 /\ ~hpa

\* The host is always served by a route that exists.
HostServed == srv \cap routes # {}

\* Witness: the restore can end (a configuration expects this invariant to fail).
RestoreNeverEnds == mode # "done"
\* Witness: K can be certified.
NeverCertified == ~cert
=============================================================================
