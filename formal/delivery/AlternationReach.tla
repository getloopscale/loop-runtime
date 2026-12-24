--------------------------- MODULE AlternationReach ---------------------------
\* Witness for the route alternation of ApplyDesign (#1071): an app under HTTP
\* at zero goes to zero behind the interceptor, a request the interceptor holds
\* wakes it, and its route comes back to the Service on every router, all
\* without leaving the mode. scale-alternate-safety would pass vacuously if
\* this were unreachable.
\*
\* The witness asks that KEDA's own write took the workload from zero to one
\* after the interceptor held the request (woke): another writer, such as a
\* late retry of the HPA, can also wake it, and that does not show the HTTP
\* path. alternation-reach expects AlternationUnreached violated, with the
\* round trip as the trace; alternation-without-http-wake, its negative
\* control, forbids KEDA's decision to wake from zero and finds no round trip.
EXTENDS ApplyDesign

VARIABLES held, woke

\* A request through the interceptor while the workload is at zero.
HeldAtZero(s, f) == \E u \in Units : u[2] = "srv" /\ s[u].mode = "http0" /\ s[u].rep = 0
                                    /\ \E q \in f : q[2] = u /\ q[3] = "icpt"

\* KEDA's write lands and takes the workload from zero to one.
KedaWakes(u) == sc[u].rep = 0 /\ sc'[u].rep >= 1 /\ sc[u].ka # -1 /\ sc'[u].ka = -1

ReachSpec == Init /\ held = FALSE /\ woke = FALSE
  /\ [][Next /\ held' = (held \/ HeldAtZero(sc', inflight'))
          /\ woke' = (woke \/ (held /\ \E u \in Units : u[2] = "srv" /\ KedaWakes(u)))]_<<vars, held, woke>>

\* The mode never leaves HTTP at zero once entered, nothing pauses, and the
\* operator raises the minimum only once the app is awake (its GLoadWake).
Constrained ==
  /\ \A u \in Units : sc'[u].mode \in {sc[u].mode, "http0"}
  /\ pz' = pz
  /\ \A u \in Units : (sc[u].min0 /\ ~sc'[u].min0 /\ sc'[u].mode = "http0") => sc[u].rep >= 1

\* Negative control: KEDA never decides to wake a workload at zero.
WithoutHttpWake ==
  /\ Constrained
  /\ \A u \in Units : ~(sc[u].kd = -1 /\ sc[u].rep = 0 /\ sc'[u].kd >= 1)

AlternationUnreached ==
  ~(woke /\ \E u \in Units : u[2] = "srv" /\ sc[u].mode = "http0" /\ sc[u].route = "svc"
                            /\ OnService(u) /\ sc[u].rep >= 1)
=============================================================================
