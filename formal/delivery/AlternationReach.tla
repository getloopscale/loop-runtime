--------------------------- MODULE AlternationReach ---------------------------
\* Witness for the route alternation of ApplyDesign (#1071): an app under HTTP
\* at zero goes to zero behind the interceptor, wakes, and its route comes back
\* to the Service, all without leaving the mode. scale-alternate-safety would
\* pass vacuously if this were unreachable; the check expects AlternationUnreached
\* to be violated, with the round trip as the trace.
EXTENDS ApplyDesign

VARIABLE wasZero

AtZero(s) == \E u \in Units : u[2] = "srv" /\ s[u].mode = "http0" /\ s[u].rep = 0 /\ s[u].route = "icpt"

ReachSpec == Init /\ wasZero = FALSE /\ [][Next /\ wasZero' = (wasZero \/ AtZero(sc'))]_<<vars, wasZero>>

\* The mode never leaves HTTP at zero once entered, and nothing pauses: the
\* round trip comes from the alternation alone.
StaysInHttpZero == (\A u \in Units : sc'[u].mode \in {sc[u].mode, "http0"}) /\ pz' = pz

AlternationUnreached ==
  ~(wasZero /\ \E u \in Units : u[2] = "srv" /\ sc[u].mode = "http0" /\ sc[u].route = "svc" /\ sc[u].rep >= 1)
=============================================================================
