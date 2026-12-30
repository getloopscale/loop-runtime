----------------------------- MODULE PreviewRoute -----------------------------
(***************************************************************************)
(* The proof of a candidate server through its preview twin (#1967).       *)
(*                                                                         *)
(* A revision that changes a server's workload runs a new instance (B)     *)
(* beside the confirmed one (A). The stable route leads to A until the     *)
(* record confirms B, and the API confirms B only once B is Ready, which   *)
(* for a server means its route was proven on every router. Through the    *)
(* stable route alone that proof never comes, so the second deploy never   *)
(* activates (negative control without GTwin).                             *)
(*                                                                         *)
(* The cell writes a twin of each stable route to B, on the private        *)
(* preview entry point, matching B's instance header. Each router installs *)
(* it on its own time; a router may run an old chart with no preview       *)
(* entry point, and a router pod may start late. The prober asks each      *)
(* router with B's header. A's twin, left from A's own proof, stays on the *)
(* same host.                                                              *)
(*                                                                         *)
(* What holds:                                                             *)
(* - public traffic reaches B only once B is activated (PreviewIsPrivate); *)
(*   what the operator writes is refused unless its entry points are       *)
(*   exactly preview (GAdmission), whatever the writer sends;              *)
(* - an activated B was served through its own twin on every router        *)
(*   running at the activation (ActivatedServedThroughItsTwin);            *)
(* - A is retired only once every router serves B on the stable route      *)
(*   (NoTrafficCut);                                                       *)
(* - with no candidate given up, B is activated and A retired              *)
(*   (SecondDeployActivates, OldInstanceRetired).                          *)
(***************************************************************************)
EXTENDS FiniteSets

CONSTANTS
  Routers,       \* every router pod the run may have
  Initial,       \* the router pods running at the start
  OldChart,      \* the router pods that start on a chart without the preview entry point
  GTwin,         \* the cell writes a preview twin for the candidate
  GHeader,       \* a twin matches its instance header, and the prober sends it
  GProofAll,     \* the activation needs the proof on every running router
  GAdmission,    \* admission refuses a twin whose entry points are not exactly preview
  GPreviewOnly,  \* the operator writes the twin on preview alone
  GConverged,    \* A is retired only once every router serves B on the stable route
  GMayAbandon    \* the candidate may be given up instead of activated

ASSUME Initial \subseteq Routers /\ Initial # {} /\ OldChart \subseteq Initial

EntryPoints == {"websecure", "preview"}
\* What the operator may send as a twin's entry points: exactly preview, none
\* (Traefik then attaches the route to every entry point), or a mixed list.
Sent == IF GPreviewOnly THEN {{"preview"}} ELSE {{"preview"}, {}, {"preview", "websecure"}}

VARIABLES
  alive,        \* the router pods running
  chart,        \* each router pod's chart: "old" (no preview entry point) or "new"
  twin,         \* the twin object in the cluster: written, and its entry points
  installed,    \* each router pod's copy of the twin: loaded, and its entry points
  proven,       \* the router pods the prober saw answer from B through B's twin
  active,       \* the API activated B and the record confirmed it
  provedAt,     \* the router pods running at the activation
  stableObj,    \* the instance the stable route object leads to
  stable,       \* the instance each router pod's copy of the stable route leads to
  retired,      \* A is retired
  abandoned,    \* the candidate was given up
  publicB,      \* a public request reached B
  cut           \* a public request met a stable route to the retired A
vars == <<alive, chart, twin, installed, proven, active, provedAt, stableObj, stable,
          retired, abandoned, publicB, cut>>

TypeOK ==
  /\ alive \subseteq Routers /\ proven \subseteq Routers /\ provedAt \subseteq Routers
  /\ chart \in [Routers -> {"old", "new"}]
  /\ twin \in [written : BOOLEAN, ep : SUBSET EntryPoints]
  /\ installed \in [Routers -> [loaded : BOOLEAN, ep : SUBSET EntryPoints]]
  /\ stableObj \in {"A", "B"} /\ stable \in [Routers -> {"A", "B"}]
  /\ active \in BOOLEAN /\ retired \in BOOLEAN /\ abandoned \in BOOLEAN
  /\ publicB \in BOOLEAN /\ cut \in BOOLEAN

Init ==
  /\ alive = Initial
  /\ chart = [r \in Routers |-> IF r \in OldChart THEN "old" ELSE "new"]
  /\ twin = [written |-> FALSE, ep |-> {}]
  /\ installed = [r \in Routers |-> [loaded |-> FALSE, ep |-> {}]]
  /\ proven = {} /\ provedAt = {}
  /\ stableObj = "A" /\ stable = [r \in Routers |-> "A"]
  /\ active = FALSE /\ retired = FALSE /\ abandoned = FALSE
  /\ publicB = FALSE /\ cut = FALSE

\* The entry points a router pod has, and those a route with entry points e
\* attaches to there: Traefik attaches a route that names none to all of them,
\* and disables one that names only entry points it lacks.
Has(r) == IF chart[r] = "new" THEN EntryPoints ELSE {"websecure"}
Attached(e, r) == IF e = {} THEN Has(r) ELSE e \cap Has(r)
TwinOn(r, point) == installed[r].loaded /\ point \in Attached(installed[r].ep, r)

\* The operator writes B's twin; admission refuses a list that is not exactly preview.
WriteTwin(e) ==
  /\ GTwin /\ ~twin.written /\ ~active /\ ~abandoned
  /\ e \in Sent /\ (GAdmission => e = {"preview"})
  /\ twin' = [written |-> TRUE, ep |-> e]
  /\ UNCHANGED <<alive, chart, installed, proven, active, provedAt, stableObj, stable,
                 retired, abandoned, publicB, cut>>

\* A router pod loads the twin, on its own time.
InstallTwin(r) ==
  /\ r \in alive /\ twin.written /\ installed[r] # [loaded |-> TRUE, ep |-> twin.ep]
  /\ installed' = [installed EXCEPT ![r] = [loaded |-> TRUE, ep |-> twin.ep]]
  /\ UNCHANGED <<alive, chart, twin, proven, active, provedAt, stableObj, stable,
                 retired, abandoned, publicB, cut>>

\* A router pod's chart gains the preview entry point.
Upgrade(r) ==
  /\ chart[r] = "old"
  /\ chart' = [chart EXCEPT ![r] = "new"]
  /\ UNCHANGED <<alive, twin, installed, proven, active, provedAt, stableObj, stable,
                 retired, abandoned, publicB, cut>>

\* A router pod starts late; it loads every route as it starts, on the new chart.
Join(r) ==
  /\ r \notin alive
  /\ alive' = alive \cup {r}
  /\ chart' = [chart EXCEPT ![r] = "new"]
  /\ installed' = [installed EXCEPT ![r] = [loaded |-> twin.written, ep |-> twin.ep]]
  /\ stable' = [stable EXCEPT ![r] = stableObj]
  /\ UNCHANGED <<twin, proven, active, provedAt, stableObj, retired, abandoned, publicB, cut>>

\* What a router pod answers on preview to a request with B's header. A's twin,
\* on the preview entry point of every new chart, matches the same host. With
\* the header, B's twin answers if the pod has it; without, the pod keeps
\* answering from A's (the worst order Traefik may take).
PreviewAnswer(r) ==
  LET hasB == TwinOn(r, "preview")
      hasA == chart[r] = "new"
  IN IF GHeader THEN (IF hasB THEN "B" ELSE "none")
     ELSE IF hasA THEN "A" ELSE IF hasB THEN "B" ELSE "none"

\* The prober asks a router pod through a port forward, with B's header.
Probe(r) ==
  /\ r \in alive /\ ~active /\ PreviewAnswer(r) = "B"
  /\ proven' = proven \cup {r}
  /\ UNCHANGED <<alive, chart, twin, installed, active, provedAt, stableObj, stable,
                 retired, abandoned, publicB, cut>>

\* The certification, the API's activation and the record's confirmation.
Activate ==
  /\ ~active /\ ~abandoned
  /\ IF GProofAll THEN alive \subseteq proven ELSE proven # {}
  /\ active' = TRUE /\ provedAt' = alive
  /\ UNCHANGED <<alive, chart, twin, installed, proven, stableObj, stable,
                 retired, abandoned, publicB, cut>>

Abandon ==
  /\ GMayAbandon /\ ~active /\ ~abandoned
  /\ abandoned' = TRUE
  /\ UNCHANGED <<alive, chart, twin, installed, proven, active, provedAt, stableObj, stable,
                 retired, publicB, cut>>

\* The stable route follows the record (#1719), and each router pod loads it.
SwitchStable ==
  /\ active /\ stableObj = "A"
  /\ stableObj' = "B"
  /\ UNCHANGED <<alive, chart, twin, installed, proven, active, provedAt, stable,
                 retired, abandoned, publicB, cut>>
InstallStable(r) ==
  /\ r \in alive /\ stable[r] # stableObj
  /\ stable' = [stable EXCEPT ![r] = stableObj]
  /\ UNCHANGED <<alive, chart, twin, installed, proven, active, provedAt, stableObj,
                 retired, abandoned, publicB, cut>>

\* A's retirement, after RouteConverged when GConverged.
Retire ==
  /\ active /\ stableObj = "B" /\ ~retired
  /\ GConverged => \A r \in alive : stable[r] = "B"
  /\ retired' = TRUE
  /\ UNCHANGED <<alive, chart, twin, installed, proven, active, provedAt, stableObj, stable,
                 abandoned, publicB, cut>>

\* A public request on websecure of a router pod: the stable route, and B's
\* twin when its entry points attach it there.
PublicRequest(r) ==
  /\ r \in alive
  /\ publicB' = (publicB \/ stable[r] = "B" \/ TwinOn(r, "websecure"))
  /\ cut' = (cut \/ (retired /\ stable[r] = "A"))
  /\ UNCHANGED <<alive, chart, twin, installed, proven, active, provedAt, stableObj, stable,
                 retired, abandoned>>

Next ==
  \/ \E e \in Sent : WriteTwin(e)
  \/ Activate \/ Abandon \/ SwitchStable \/ Retire
  \/ \E r \in Routers : InstallTwin(r) \/ Upgrade(r) \/ Join(r) \/ Probe(r)
                        \/ InstallStable(r) \/ PublicRequest(r)

Spec ==
  /\ Init /\ [][Next]_vars
  /\ WF_vars(\E e \in Sent : WriteTwin(e))
  /\ WF_vars(Activate) /\ WF_vars(SwitchStable) /\ WF_vars(Retire)
  /\ \A r \in Routers : WF_vars(InstallTwin(r)) /\ WF_vars(Upgrade(r)) /\ WF_vars(Probe(r))
                        /\ WF_vars(InstallStable(r))

\* Public traffic reaches B only once B is activated.
PreviewIsPrivate == publicB => active

\* An activated B answered the prober through its own twin on every router pod
\* running at the activation.
ActivatedServedThroughItsTwin == active => provedAt \subseteq proven

\* A is retired only once every running router pod's stable route leads to B.
NoTrafficCut == ~cut

SecondDeployActivates == <>active
OldInstanceRetired == <>retired
==============================================================================
