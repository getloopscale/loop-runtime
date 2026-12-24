--------------------------- MODULE RouteHysteresis ---------------------------
(***************************************************************************)
(* The route of an app under HTTP at zero settles when its load settles    *)
(* (#1071).                                                                *)
(*                                                                         *)
(* ApplyDesign checks that every switch of the route keeps the app         *)
(* reachable; it bounds the switches with ScaleBudget to keep the state    *)
(* space finite, so it says nothing about how often they happen. This      *)
(* model has no budget. It checks that the operator's own rules stop the   *)
(* route from flapping: under a load that no longer changes, the route     *)
(* ends on one side and stays there.                                       *)
(*                                                                         *)
(* One app. The load is the environment: busy or idle, changing at any     *)
(* time. KEDA scales to zero only with minimum 0 and no load, and wakes    *)
(* the app when the interceptor holds a request. The operator moves the    *)
(* route between the Service and the interceptor and writes the minimum.   *)
(* Its hysteresis, one guard per step: it moves towards zero only after it *)
(* observed the app quiet over a whole window (quiet), and back only on    *)
(* load. The window's length is time and is not modelled: an Observe step  *)
(* stands for a window that ended idle, so this model bounds nothing in   *)
(* time: it says the route settles once the load settles, not how fast.    *)
(* The load the operator reads must be visible on both routes: the         *)
(* request count of the app's router in Traefik is; the interceptor's     *)
(* queue is not, once the route is on the Service.                         *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
  GQuietToInterceptor, \* the route moves to the interceptor only after a quiet window
  GQuietDoze,          \* the minimum drops to 0 only after a quiet window
  GLoadWake,           \* the minimum goes back to 1 only on load
  GLoadToService,      \* the route goes back to the Service only once a request ended the window
  GReplicaToService    \* ... and only with a ready replica (negative control of Reachable)

VARIABLES load, rep, min0, route, quiet
vars == <<load, rep, min0, route, quiet>>

TypeOK ==
  /\ load \in {"busy", "idle"} /\ rep \in {0, 1} /\ min0 \in BOOLEAN
  /\ route \in {"svc", "icpt"} /\ quiet \in BOOLEAN

Init == load = "busy" /\ rep = 1 /\ min0 = FALSE /\ route = "svc" /\ quiet = FALSE

\* The environment. A request resets the window.
Load(l) == load' = l /\ quiet' = (quiet /\ l = "idle") /\ UNCHANGED <<rep, min0, route>>

\* KEDA, within the minimum the operator wrote.
ScaleToZero == min0 /\ load = "idle" /\ rep = 1 /\ rep' = 0 /\ UNCHANGED <<load, min0, route, quiet>>
\* From zero, a request the interceptor holds wakes the workload, and so does
\* a minimum of one (KEDA restores the minimum with or without load).
WakeFromZero == rep = 0 /\ (~min0 \/ (route = "icpt" /\ load = "busy")) /\ rep' = 1 /\ UNCHANGED <<load, min0, route, quiet>>

\* The operator. The order of the writes is ApplyDesign's; the hysteresis is here.
Observe == load = "idle" /\ ~quiet /\ quiet' = TRUE /\ UNCHANGED <<load, rep, min0, route>>
ToInterceptor == route = "svc" /\ (GQuietToInterceptor => quiet) /\ route' = "icpt" /\ UNCHANGED <<load, rep, min0, quiet>>
Doze == route = "icpt" /\ ~min0 /\ (GQuietDoze => quiet) /\ min0' = TRUE /\ UNCHANGED <<load, rep, route, quiet>>
\* The operator raises the minimum on load, before the replica is ready: the
\* written minimum is not a ready endpoint, so ToService waits for one.
Wake == min0 /\ (GLoadWake => load = "busy") /\ min0' = FALSE /\ UNCHANGED <<load, rep, route, quiet>>
ToService == route = "icpt" /\ ~min0 /\ (GReplicaToService => rep = 1) /\ (GLoadToService => ~quiet) /\ route' = "svc"
             /\ UNCHANGED <<load, rep, min0, quiet>>

Next ==
  \/ \E l \in {"busy", "idle"} : Load(l)
  \/ ScaleToZero \/ WakeFromZero
  \/ Observe \/ ToInterceptor \/ Doze \/ Wake \/ ToService

\* The load gets no fairness: it may change forever, or stop changing.
Spec == Init /\ [][Next]_vars
  /\ WF_vars(ScaleToZero) /\ WF_vars(WakeFromZero) /\ WF_vars(Observe)
  /\ WF_vars(ToInterceptor) /\ WF_vars(Doze) /\ WF_vars(Wake) /\ WF_vars(ToService)

\* The Service gets the host only with a replica behind it.
Reachable == route = "svc" => rep = 1

\* Once the load stops changing, the operator stops writing: neither the route
\* nor the minimum changes again.
RouteSettles == (<>[][UNCHANGED load]_load) => <>[][UNCHANGED <<route, min0>>]_<<route, min0>>

\* And it settles on the side the load asks for: on the Service under load,
\* at zero behind the interceptor without it.
SettlesWhereLoadSays ==
  /\ (<>[](load = "busy")) => <>[](route = "svc")
  /\ (<>[](load = "idle")) => <>[](route = "icpt" /\ rep = 0)
=============================================================================
