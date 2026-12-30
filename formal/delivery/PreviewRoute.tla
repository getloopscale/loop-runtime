----------------------------- MODULE PreviewRoute -----------------------------
(***************************************************************************)
(* The proof of a candidate server through its preview twin (#1967).       *)
(*                                                                         *)
(* A revision that changes a server's workload runs a new instance beside *)
(* the confirmed one (A). The stable route leads to A until the record     *)
(* confirms the candidate, and the API confirms it only once it is Ready,  *)
(* which for a server means its route was proven on every router. Through *)
(* the stable route alone that proof never comes: no twin, no activation  *)
(* (negative control without GTwin). The model takes that from #1967 and   *)
(* does not try a proof through the stable route.                          *)
(*                                                                         *)
(* The cell writes a twin of the stable route to the candidate's instance, *)
(* on the private preview entry point, matching the instance's header.     *)
(* Each router loads it on its own time. A router pod may run an old chart *)
(* with no preview entry point, start late, or go away and come back. The  *)
(* candidate B may be superseded by C, or given up. A's twin, left from    *)
(* A's own proof, stays on the same host.                                  *)
(*                                                                         *)
(* The certification is one pass of the prober over the router pods       *)
(* running at that moment, recorded with the instance it proved (Certify); *)
(* the API activates later, from that record (Activate). A pod that starts *)
(* after the certification is not covered by it: the switch's              *)
(* RouteConverged covers it, on the stable route (NoTrafficCut).            *)
(*                                                                         *)
(* What holds:                                                             *)
(* - public traffic reaches only A or the activated instance               *)
(*   (PreviewIsPrivate): admission refuses a twin whose entry points are   *)
(*   not exactly preview (GAdmission), whatever the operator sends;        *)
(* - the activated instance is the one the certification proved, through  *)
(*   its own twin on every pod running at the certification                *)
(*   (ActivatedServedThroughItsTwin, GProofAll, GBound);                   *)
(* - a candidate given up is never activated (NoAbandonedActivation);      *)
(* - A is retired only once every running pod's stable route leads to the  *)
(*   activated instance (NoTrafficCut);                                    *)
(* - with no candidate given up, and the router rollout finished (Upgrade  *)
(*   is fair), the candidate is activated and A retired                    *)
(*   (SecondDeployActivates, OldInstanceRetired).                          *)
(*                                                                         *)
(* Assumptions: a starting pod is asked only once it has loaded its routes *)
(* (Join loads them in the same step), and a twin, once loaded, stays      *)
(* until its pod goes, so a recorded certification is never revoked; the   *)
(* code certifies again on every pass, which is no weaker for safety.      *)
(*                                                                         *)
(* Out of scope, covered by tests: revisions that share the workload root  *)
(* and get no twin (proven through the stable route, as today), A to B to  *)
(* A (the prober expects the revision the instance was created for), a     *)
(* Deployment replaced after the proof (WorkloadReplaced), an Abandon      *)
(* against a late write of the candidate, the twin's Middlewares and TLS   *)
(* option (each can only disable the twin, which delays the proof), a pod  *)
(* of an old ReplicaSet that starts again (it delays the proof), and the   *)
(* component's digest after the confirmation.                              *)
(***************************************************************************)
EXTENDS FiniteSets, Naturals

CONSTANTS
  Routers,       \* every router pod the run may have
  Initial,       \* the router pods running at the start
  OldChart,      \* the router pods that start on a chart without the preview entry point
  GTwin,         \* the cell writes a preview twin for the candidate
  GHeader,       \* a twin matches its instance header, and the prober sends it
  GProofAll,     \* the certification needs the proof on every running pod
  GBound,        \* the activation needs a certification of the current candidate
  GFinal,        \* a candidate given up is never activated
  GAdmission,    \* admission refuses a twin whose entry points are not exactly preview
  GPreviewOnly,  \* the operator writes the twin on preview alone
  GConverged,    \* A is retired only once every pod serves the new instance on the stable route
  GChurn,        \* router pods may go away and come back
  GSupersede,    \* B may be superseded by C before its activation
  GMayAbandon    \* the candidate may be given up with no successor

ASSUME Initial \subseteq Routers /\ Initial # {} /\ OldChart \subseteq Initial

Candidates == {"B", "C"}
Instances == {"A"} \cup Candidates
EntryPoints == {"websecure", "preview"}
\* What the operator may send as a twin's entry points: exactly preview, none
\* (Traefik then attaches the route to every entry point), or a mixed list.
Sent == IF GPreviewOnly THEN {{"preview"}} ELSE {{"preview"}, {}, {"preview", "websecure"}}

VARIABLES
  alive,        \* the router pods running
  chart,        \* each pod's chart: "old" (no preview entry point) or "new"
  cand,         \* the current candidate
  given,        \* the candidates given up
  written,      \* the candidates whose twin is in the cluster
  twinEp,       \* the entry points of each candidate's twin
  loaded,       \* the candidates' twins each pod has loaded
  certFor,      \* the instance the last certification proved, or "none"
  certOn,       \* the pods running at that certification
  answered,     \* the pods that answered from that instance through its twin then
  active,       \* the API activated a candidate and the record confirmed it
  activeInst,   \* the activated instance, or "none"
  stableObj,    \* the instance the stable route object leads to
  stable,       \* the instance each pod's copy of the stable route leads to
  retired,      \* A is retired
  leak,         \* a public request reached an instance that was not A and not activated
  cut           \* a public request met a stable route to the retired A
vars == <<alive, chart, cand, given, written, twinEp, loaded, certFor, certOn, answered,
          active, activeInst, stableObj, stable, retired, leak, cut>>

TypeOK ==
  /\ alive \subseteq Routers /\ certOn \subseteq Routers /\ answered \subseteq Routers
  /\ chart \in [Routers -> {"old", "new"}]
  /\ cand \in Candidates /\ given \subseteq Candidates /\ written \subseteq Candidates
  /\ twinEp \in [Candidates -> SUBSET EntryPoints]
  /\ loaded \in [Routers -> SUBSET Candidates]
  /\ certFor \in Candidates \cup {"none"} /\ activeInst \in Candidates \cup {"none"}
  /\ stableObj \in Instances /\ stable \in [Routers -> Instances]
  /\ active \in BOOLEAN /\ retired \in BOOLEAN /\ leak \in BOOLEAN /\ cut \in BOOLEAN

Init ==
  /\ alive = Initial
  /\ chart = [r \in Routers |-> IF r \in OldChart THEN "old" ELSE "new"]
  /\ cand = "B" /\ given = {} /\ written = {}
  /\ twinEp = [i \in Candidates |-> {}]
  /\ loaded = [r \in Routers |-> {}]
  /\ certFor = "none" /\ certOn = {} /\ answered = {}
  /\ active = FALSE /\ activeInst = "none"
  /\ stableObj = "A" /\ stable = [r \in Routers |-> "A"]
  /\ retired = FALSE /\ leak = FALSE /\ cut = FALSE

\* The entry points a pod has, and those a route with entry points e attaches
\* to there: Traefik attaches a route that names none to all of them, and
\* disables one that names only entry points it lacks: observed on Traefik
\* v3.8.2 and in kind (operator-apply-kind run 52671899531,
\* TestARouteOnAnEntryPointTheRoutersLackIsDisabledByEveryRouter; #1967).
Has(r) == IF chart[r] = "new" THEN EntryPoints ELSE {"websecure"}
Attached(e, r) == IF e = {} THEN Has(r) ELSE e \cap Has(r)
TwinOn(r, i, point) == i \in loaded[r] /\ point \in Attached(twinEp[i], r)

\* What a pod answers on preview to a request with instance i's header. A's
\* twin is on the preview entry point of every new chart, for the same host.
\* With the header, i's twin answers if the pod has it; without, a pod with
\* the preview entry point keeps answering from A's (the worst order Traefik
\* may take), and one without answers nothing on it.
PreviewAnswer(r, i) ==
  IF GHeader THEN (IF TwinOn(r, i, "preview") THEN i ELSE "none")
  ELSE IF chart[r] = "new" THEN "A" ELSE "none"

Open == ~active /\ cand \notin given

\* The operator writes the candidate's twin; admission refuses a list that is
\* not exactly preview.
WriteTwin(e) ==
  /\ GTwin /\ Open /\ cand \notin written
  /\ e \in Sent /\ (GAdmission => e = {"preview"})
  /\ written' = written \cup {cand} /\ twinEp' = [twinEp EXCEPT ![cand] = e]
  /\ UNCHANGED <<alive, chart, cand, given, loaded, certFor, certOn, answered, active,
                 activeInst, stableObj, stable, retired, leak, cut>>

\* A pod loads a twin, on its own time.
InstallTwin(r, i) ==
  /\ r \in alive /\ i \in written /\ i \notin loaded[r]
  /\ loaded' = [loaded EXCEPT ![r] = @ \cup {i}]
  /\ UNCHANGED <<alive, chart, cand, given, written, twinEp, certFor, certOn, answered,
                 active, activeInst, stableObj, stable, retired, leak, cut>>

\* A pod's chart gains the preview entry point.
Upgrade(r) ==
  /\ chart[r] = "old"
  /\ chart' = [chart EXCEPT ![r] = "new"]
  /\ UNCHANGED <<alive, cand, given, written, twinEp, loaded, certFor, certOn, answered,
                 active, activeInst, stableObj, stable, retired, leak, cut>>

\* A pod starts, late or again; it loads every route as it starts. A pod
\* that comes back keeps its chart; one that never ran starts on the new one.
Join(r) ==
  /\ r \notin alive
  /\ alive' = alive \cup {r}
  /\ chart' = IF r \in Initial THEN chart ELSE [chart EXCEPT ![r] = "new"]
  /\ loaded' = [loaded EXCEPT ![r] = written]
  /\ stable' = [stable EXCEPT ![r] = stableObj]
  /\ UNCHANGED <<cand, given, written, twinEp, certFor, certOn, answered, active,
                 activeInst, stableObj, retired, leak, cut>>

\* A pod goes away, with everything it loaded; one always stays.
Leave(r) ==
  /\ GChurn /\ r \in alive /\ Cardinality(alive) > 1
  /\ alive' = alive \ {r} /\ loaded' = [loaded EXCEPT ![r] = {}]
  /\ UNCHANGED <<chart, cand, given, written, twinEp, certFor, certOn, answered, active,
                 activeInst, stableObj, stable, retired, leak, cut>>

\* One pass of the prober over the pods running now, with the candidate's
\* header, recorded with the instance it proved. It keeps nothing from an
\* earlier pass.
Certify ==
  LET ok == {r \in alive : PreviewAnswer(r, cand) = cand}
  IN /\ Open /\ ok # {} /\ (GProofAll => ok = alive)
     /\ certFor' = cand /\ certOn' = alive /\ answered' = ok
     /\ UNCHANGED <<alive, chart, cand, given, written, twinEp, loaded, active, activeInst,
                    stableObj, stable, retired, leak, cut>>

\* The API's activation and the record's confirmation, from the recorded
\* certification.
Activate ==
  /\ ~active /\ certFor # "none"
  /\ GBound => certFor = cand
  /\ GFinal => cand \notin given
  /\ active' = TRUE /\ activeInst' = cand
  /\ UNCHANGED <<alive, chart, cand, given, written, twinEp, loaded, certFor, certOn,
                 answered, stableObj, stable, retired, leak, cut>>

\* B is superseded by C before its activation; B's certification stays on record.
Supersede ==
  /\ GSupersede /\ ~active /\ cand = "B"
  /\ cand' = "C" /\ given' = given \cup {"B"}
  /\ UNCHANGED <<alive, chart, written, twinEp, loaded, certFor, certOn, answered, active,
                 activeInst, stableObj, stable, retired, leak, cut>>

\* The candidate is given up with no successor; its twin stays until its
\* instance is retired, and leads only to it, on preview.
Abandon ==
  /\ GMayAbandon /\ Open
  /\ given' = given \cup {cand}
  /\ UNCHANGED <<alive, chart, cand, written, twinEp, loaded, certFor, certOn, answered,
                 active, activeInst, stableObj, stable, retired, leak, cut>>

\* The stable route follows the record (#1719), and each pod loads it.
SwitchStable ==
  /\ active /\ stableObj # activeInst
  /\ stableObj' = activeInst
  /\ UNCHANGED <<alive, chart, cand, given, written, twinEp, loaded, certFor, certOn,
                 answered, active, activeInst, stable, retired, leak, cut>>
InstallStable(r) ==
  /\ r \in alive /\ stable[r] # stableObj
  /\ stable' = [stable EXCEPT ![r] = stableObj]
  /\ UNCHANGED <<alive, chart, cand, given, written, twinEp, loaded, certFor, certOn,
                 answered, active, activeInst, stableObj, retired, leak, cut>>

\* A's retirement, after RouteConverged when GConverged.
Retire ==
  /\ active /\ stableObj = activeInst /\ ~retired
  /\ GConverged => \A r \in alive : stable[r] = activeInst
  /\ retired' = TRUE
  /\ UNCHANGED <<alive, chart, cand, given, written, twinEp, loaded, certFor, certOn,
                 answered, active, activeInst, stableObj, stable, leak, cut>>

\* A public request on websecure of a pod: the stable route, and every twin
\* whose entry points attach it there.
PublicRequest(r) ==
  LET reach == {stable[r]} \cup {i \in Candidates : TwinOn(r, i, "websecure")}
  IN /\ r \in alive
     /\ leak' = (leak \/ \E i \in reach : i # "A" /\ ~(active /\ i = activeInst))
     /\ cut' = (cut \/ (retired /\ stable[r] = "A"))
     /\ UNCHANGED <<alive, chart, cand, given, written, twinEp, loaded, certFor, certOn,
                    answered, active, activeInst, stableObj, stable, retired>>

Next ==
  \/ \E e \in Sent : WriteTwin(e)
  \/ Certify \/ Activate \/ Supersede \/ Abandon \/ SwitchStable \/ Retire
  \/ \E r \in Routers : \/ Upgrade(r) \/ Join(r) \/ Leave(r) \/ InstallStable(r)
                        \/ PublicRequest(r) \/ \E i \in Candidates : InstallTwin(r, i)

\* Leave, Supersede, Abandon and PublicRequest are not fair: they may happen,
\* never must. Upgrade is: the router rollout finishes.
Spec ==
  /\ Init /\ [][Next]_vars
  /\ WF_vars(\E e \in Sent : WriteTwin(e))
  /\ SF_vars(Certify) /\ WF_vars(Activate) /\ WF_vars(SwitchStable) /\ WF_vars(Retire)
  /\ \A r \in Routers : WF_vars(Upgrade(r)) /\ WF_vars(InstallStable(r))
                        /\ \A i \in Candidates : WF_vars(InstallTwin(r, i))

\* Public traffic reaches only A or the activated instance.
PreviewIsPrivate == ~leak

\* The activated instance is the one the recorded certification proved, and
\* it answered through its own twin on every pod running at that certification.
ActivatedServedThroughItsTwin == active => (certFor = activeInst /\ certOn \subseteq answered)

\* A candidate given up is never activated.
NoAbandonedActivation == active => activeInst \notin given

\* A is retired only once every running pod's stable route leads away from it.
NoTrafficCut == ~cut

SecondDeployActivates == <>active
OldInstanceRetired == <>retired
==============================================================================
