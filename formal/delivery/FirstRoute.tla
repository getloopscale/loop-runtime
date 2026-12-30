------------------------------ MODULE FirstRoute ------------------------------
(***************************************************************************)
(* The stable route of a component with no confirmed instance (#1715).    *)
(*                                                                         *)
(* ApplyDesign starts from an activated revision 1, and there its          *)
(* StableRouteServesActivated holds: the stable route reaches only an      *)
(* instance the core activated. On a first deploy, or for a component new *)
(* in the candidate, there is no such instance. The cell then writes the   *)
(* stable route to the candidate's own Service on its first pass           *)
(* (releaseapply placement, Serving), and the route proof of B27, which    *)
(* the certification needs, asks the routers through that route. A route   *)
(* held until the certification would never be proven, so the revision    *)
(* would never activate (negative control without GRouteFirst).            *)
(*                                                                         *)
(* What holds instead: public traffic reaches only pods that passed their *)
(* readiness. The EndpointSlice of the Service lists only ready pods,      *)
(* since the cell refuses a Service with publishNotReadyAddresses          *)
(* (celldelivery.ParseSnapshot); without that rule the endpoints list     *)
(* every pod (negative control without GReadyEndpoints).                   *)
(*                                                                         *)
(* A pod that was ready and stopped answering its probe may still take a  *)
(* request until the next sync of the EndpointSlice: that is Kubernetes's *)
(* own lag and the invariant allows it. A pod that never passed its        *)
(* readiness never takes one.                                              *)
(*                                                                         *)
(* The API may end the candidate before it activates it (outcome Failed,   *)
(* Cancelled or Superseded; #1952). Nothing is then confirmed to restore,  *)
(* so the cell retires the candidate's own roots: the route first, then    *)
(* the instance, with no router probe, since no confirmed instance exists  *)
(* for the routers to serve. Without that rule the route keeps leading to  *)
(* the refused pods (negative control without GRetireRefused); with the    *)
(* instance retired first, the route leads to an instance that is gone     *)
(* (negative control without GRouteFirstOut). route is the IngressRoute    *)
(* in the API: a router that still holds it after its deletion answers     *)
(* the refused host with an error until it reloads, which this model does  *)
(* not represent.                                                          *)
(***************************************************************************)
EXTENDS FiniteSets

CONSTANTS
  Pods,            \* the candidate's pods
  GRouteFirst,     \* the stable route is written on the candidate's first pass
  GReadyEndpoints, \* the EndpointSlice lists only ready pods (no publishNotReadyAddresses)
  GRetireRefused,  \* a candidate the API ended with nothing confirmed has its roots retired
  GRouteFirstOut   \* of those roots, the route goes before the instance

VARIABLES pod, passed, eps, route, proof, active, reached, ended, instance
vars == <<pod, passed, eps, route, proof, active, reached, ended, instance>>

TypeOK ==
  /\ pod \in [Pods -> {"starting", "ready", "unready"}]
  /\ passed \subseteq Pods /\ eps \subseteq Pods /\ reached \subseteq Pods
  /\ route \in BOOLEAN /\ proof \in BOOLEAN /\ active \in BOOLEAN
  /\ ended \in BOOLEAN /\ instance \in BOOLEAN

Init ==
  /\ pod = [p \in Pods |-> "starting"]
  /\ passed = {} /\ eps = {} /\ reached = {}
  /\ route = FALSE /\ proof = FALSE /\ active = FALSE
  /\ ended = FALSE /\ instance = TRUE

\* The cell writes the stable route to the candidate's Service. Held until the
\* activation, it is what GRouteFirst off would do.
WriteRoute ==
  /\ ~route /\ ~ended /\ (~GRouteFirst => active)
  /\ route' = TRUE
  /\ UNCHANGED <<pod, passed, eps, proof, active, reached, ended, instance>>

\* The kubelet: a pod passes its readiness probe, or stops passing it.
PodReady(p) ==
  /\ instance /\ pod[p] # "ready"
  /\ pod' = [pod EXCEPT ![p] = "ready"] /\ passed' = passed \cup {p}
  /\ UNCHANGED <<eps, route, proof, active, reached, ended, instance>>
PodUnready(p) ==
  /\ pod[p] = "ready"
  /\ pod' = [pod EXCEPT ![p] = "unready"]
  /\ UNCHANGED <<passed, eps, route, proof, active, reached, ended, instance>>

\* The EndpointSlice controller, from the pods as they are now.
SyncEndpoints ==
  /\ eps' = IF ~instance THEN {}
            ELSE IF GReadyEndpoints THEN {p \in Pods : pod[p] = "ready"} ELSE Pods
  /\ UNCHANGED <<pod, passed, route, proof, active, reached, ended, instance>>

\* A request through the stable route reaches an endpoint. The routers answer
\* from the candidate's instance, which is what the route proof of B27 asks. The
\* proof here needs an endpoint; the probe in the cell also takes an answer of
\* the revision Middleware with no endpoint behind it (routes.Prober), a
\* weaker condition that changes neither property.
Request(p) ==
  /\ route /\ instance /\ p \in eps
  /\ reached' = reached \cup {p} /\ proof' = TRUE
  /\ UNCHANGED <<pod, passed, eps, route, active, ended, instance>>

\* The certification (a ready pod and the route proven), then the core's
\* activation of the revision.
Activate ==
  /\ ~active /\ ~ended /\ proof /\ \E p \in Pods : pod[p] = "ready"
  /\ active' = TRUE
  /\ UNCHANGED <<pod, passed, eps, route, proof, reached, ended, instance>>

\* The API ends the candidate before it activates it, and the cell gives it up
\* (Settle): nothing is confirmed.
End ==
  /\ ~active /\ ~ended
  /\ ended' = TRUE
  /\ UNCHANGED <<pod, passed, eps, route, proof, active, reached, instance>>

\* The cell retires the roots of the refused candidate, the route first.
RetireRoute ==
  /\ GRetireRefused /\ ended /\ route
  /\ route' = FALSE
  /\ UNCHANGED <<pod, passed, eps, proof, active, reached, ended, instance>>
RetireInstance ==
  /\ GRetireRefused /\ ended /\ instance /\ (GRouteFirstOut => ~route)
  /\ instance' = FALSE /\ pod' = [p \in Pods |-> "unready"]
  /\ UNCHANGED <<passed, eps, route, proof, active, reached, ended>>

Next ==
  \/ WriteRoute \/ SyncEndpoints \/ Activate \/ End \/ RetireRoute \/ RetireInstance
  \/ \E p \in Pods : PodReady(p) \/ PodUnready(p) \/ Request(p)

Spec ==
  /\ Init /\ [][Next]_vars
  /\ WF_vars(WriteRoute) /\ WF_vars(SyncEndpoints) /\ SF_vars(Activate)
  /\ WF_vars(RetireRoute) /\ WF_vars(RetireInstance)
  /\ \A p \in Pods : WF_vars(PodReady(p)) /\ SF_vars(Request(p))

\* Public traffic reaches only pods that passed their readiness: before the
\* activation the route leads to the candidate, and only through its ready
\* endpoints.
TrafficReachesOnlyReadyPods == reached \subseteq passed

\* Once one pod stays ready, the first revision is activated: the route the
\* certification proves exists before the certification.
FirstDeployActivates ==
  ((<>[](\E p \in Pods : pod[p] = "ready")) /\ []~ended) => <>active

\* A route never outlives the instance it leads to. route is the IngressRoute in
\* the API, removed from every router at once: a router that drops it later may
\* lead the refused host to an instance that is gone, which this abstracts away.
NoRouteToAGoneInstance == route => instance

\* A candidate the API ended stops being served: its route and its instance go.
RefusedRevisionIsRetired == ended ~> (~route /\ ~instance)
==============================================================================
