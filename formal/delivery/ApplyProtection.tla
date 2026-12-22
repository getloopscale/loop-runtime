---------------------------- MODULE ApplyProtection ----------------------------
\* Protection and DELETE of one object on the operator's journal (#1071).
\*
\* The prune of a stale revision records a DELETE in the journal (Begin) before it
\* sends it, and the request may reach the API server at any later time: the
\* process can pause after Begin, and a lost answer leaves it pending. The
\* controller protects the object (Serve, for any role: active, served,
\* candidate, compensation) and later lets it go (Retire). Each journal step is
\* one conditional update of the journal ConfigMap, so it is atomic here.
\*
\* Guards:
\*   CheckProtectOnBegin: Begin of a DELETE is refused while the object is
\*     protected.
\*   CheckPendingOnServe: Serve is refused while a DELETE of the object is
\*     pending (recorded and not ended on evidence).
\*
\* NeverDeletedWhileProtected: no DELETE lands on the object while it is
\* protected, in either order.
EXTENDS Naturals, FiniteSets

CONSTANTS MaxDeletes, CheckProtectOnBegin, CheckPendingOnServe

Roles == {"active", "served", "candidate", "compensation"}

VARIABLES
  protect,   \* roles the journal protects the object as
  pending,   \* DELETE attempts recorded in the journal and not ended
  inflight,  \* attempts whose request may still reach the API server
  begun,     \* attempts begun so far
  live,      \* the object exists
  violated   \* a DELETE landed while the object was protected

vars == <<protect, pending, inflight, begun, live, violated>>

TypeOK ==
  /\ protect \subseteq Roles
  /\ pending \subseteq 1..MaxDeletes
  /\ inflight \subseteq pending
  /\ begun \in 0..MaxDeletes
  /\ live \in BOOLEAN
  /\ violated \in BOOLEAN

Init ==
  /\ protect = {}
  /\ pending = {}
  /\ inflight = {}
  /\ begun = 0
  /\ live = TRUE
  /\ violated = FALSE

\* The prune records a DELETE (journal update, conditional on protection).
Begin ==
  /\ begun < MaxDeletes
  /\ live
  /\ CheckProtectOnBegin => protect = {}
  /\ begun' = begun + 1
  /\ pending' = pending \cup {begun + 1}
  /\ inflight' = inflight \cup {begun + 1}
  /\ UNCHANGED <<protect, live, violated>>

\* A recorded DELETE reaches the API server, now or after a pause.
Land(a) ==
  /\ a \in inflight
  /\ inflight' = inflight \ {a}
  /\ violated' = (violated \/ (live /\ protect # {}))
  /\ live' = FALSE
  /\ UNCHANGED <<protect, pending, begun>>

\* The process dies before sending: the request never goes out, the record
\* stays pending (nothing ends it without evidence).
Abandon(a) ==
  /\ a \in inflight
  /\ inflight' = inflight \ {a}
  /\ UNCHANGED <<protect, pending, begun, live, violated>>

\* Evidence ends an attempt: the audit log shows its answer, or the object is
\* gone. Only an attempt no longer in flight can end.
Complete(a) ==
  /\ a \in pending \ inflight
  /\ pending' = pending \ {a}
  /\ UNCHANGED <<protect, inflight, begun, live, violated>>

\* The controller protects the object (journal update, conditional on no
\* pending DELETE of it).
Serve(r) ==
  /\ live
  /\ CheckPendingOnServe => pending = {}
  /\ protect' = protect \cup {r}
  /\ UNCHANGED <<pending, inflight, begun, live, violated>>

Retire(r) ==
  /\ r \in protect
  /\ protect' = protect \ {r}
  /\ UNCHANGED <<pending, inflight, begun, live, violated>>

Next ==
  \/ Begin
  \/ \E a \in 1..MaxDeletes : Land(a) \/ Abandon(a) \/ Complete(a)
  \/ \E r \in Roles : Serve(r) \/ Retire(r)

Spec == Init /\ [][Next]_vars

NeverDeletedWhileProtected == ~violated
=============================================================================
