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
(***************************************************************************)
EXTENDS FiniteSets

CONSTANTS
  Pods,            \* the candidate's pods
  GRouteFirst,     \* the stable route is written on the candidate's first pass
  GReadyEndpoints  \* the EndpointSlice lists only ready pods (no publishNotReadyAddresses)

VARIABLES pod, passed, eps, route, proof, active, reached
vars == <<pod, passed, eps, route, proof, active, reached>>

TypeOK ==
  /\ pod \in [Pods -> {"starting", "ready", "unready"}]
  /\ passed \subseteq Pods /\ eps \subseteq Pods /\ reached \subseteq Pods
  /\ route \in BOOLEAN /\ proof \in BOOLEAN /\ active \in BOOLEAN

Init ==
  /\ pod = [p \in Pods |-> "starting"]
  /\ passed = {} /\ eps = {} /\ reached = {}
  /\ route = FALSE /\ proof = FALSE /\ active = FALSE

\* The cell writes the stable route to the candidate's Service. Held until the
\* activation, it is what GRouteFirst off would do.
WriteRoute ==
  /\ ~route /\ (~GRouteFirst => active)
  /\ route' = TRUE
  /\ UNCHANGED <<pod, passed, eps, proof, active, reached>>

\* The kubelet: a pod passes its readiness probe, or stops passing it.
PodReady(p) ==
  /\ pod[p] # "ready"
  /\ pod' = [pod EXCEPT ![p] = "ready"] /\ passed' = passed \cup {p}
  /\ UNCHANGED <<eps, route, proof, active, reached>>
PodUnready(p) ==
  /\ pod[p] = "ready"
  /\ pod' = [pod EXCEPT ![p] = "unready"]
  /\ UNCHANGED <<passed, eps, route, proof, active, reached>>

\* The EndpointSlice controller, from the pods as they are now.
SyncEndpoints ==
  /\ eps' = IF GReadyEndpoints THEN {p \in Pods : pod[p] = "ready"} ELSE Pods
  /\ UNCHANGED <<pod, passed, route, proof, active, reached>>

\* A request through the stable route reaches an endpoint. The routers answer
\* from the candidate's instance, which is what the route proof of B27 asks. The
\* proof here needs an endpoint; the probe in the cell also takes an answer of
\* the revision Middleware with no endpoint behind it (routes.Prober), a
\* weaker condition that changes neither property.
Request(p) ==
  /\ route /\ p \in eps
  /\ reached' = reached \cup {p} /\ proof' = TRUE
  /\ UNCHANGED <<pod, passed, eps, route, active>>

\* The certification (a ready pod and the route proven), then the core's
\* activation of the revision.
Activate ==
  /\ ~active /\ proof /\ \E p \in Pods : pod[p] = "ready"
  /\ active' = TRUE
  /\ UNCHANGED <<pod, passed, eps, route, proof, reached>>

Next ==
  \/ WriteRoute \/ SyncEndpoints \/ Activate
  \/ \E p \in Pods : PodReady(p) \/ PodUnready(p) \/ Request(p)

Spec ==
  /\ Init /\ [][Next]_vars
  /\ WF_vars(WriteRoute) /\ WF_vars(SyncEndpoints) /\ SF_vars(Activate)
  /\ \A p \in Pods : WF_vars(PodReady(p)) /\ SF_vars(Request(p))

\* Public traffic reaches only pods that passed their readiness: before the
\* activation the route leads to the candidate, and only through its ready
\* endpoints.
TrafficReachesOnlyReadyPods == reached \subseteq passed

\* Once one pod stays ready, the first revision is activated: the route the
\* certification proves exists before the certification.
FirstDeployActivates == (<>[](\E p \in Pods : pod[p] = "ready")) => <>active
==============================================================================
