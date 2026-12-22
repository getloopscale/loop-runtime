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
\*
\* The second part is the fence on a CREATE that has no proof. The operator
\* records the CREATE (open) and sends it; the request carries the operation's
\* ID and may reach the API server at any later time. The create-uid webhook,
\* before it allows the request, moves the operation from open to admitted by a
\* conditional update. A recovery that finds no proof closes the operation by
\* the conditional update from open to aborted. Both updates race on the same
\* journal resourceVersion, so only one wins.
\*
\* Guards:
\*   CheckOpenOnAdmit: the webhook denies a request whose operation is not open.
\*   ConditionalAbort: the abort applies only to an open operation.
\*
\* NeverStoredAfterAbort: an aborted CREATE never leaves an object behind, so
\* the operation can close as never applied.
EXTENDS Naturals, FiniteSets

CONSTANTS MaxDeletes, CheckProtectOnBegin, CheckPendingOnServe,
          CheckOpenOnAdmit, ConditionalAbort

Roles == {"active", "served", "candidate", "compensation"}

VARIABLES
  protect,   \* roles the journal protects the object as
  pending,   \* DELETE attempts recorded in the journal and not ended
  inflight,  \* attempts whose request may still reach the API server
  begun,     \* attempts begun so far
  live,      \* the object exists
  violated,  \* a DELETE landed while the object was protected
  op,        \* journal state of the CREATE: none, open, admitted, aborted, done
  request,   \* the CREATE request: none, inflight, admitted (by the webhook), gone
  stored     \* the API server stored the created object

vars == <<protect, pending, inflight, begun, live, violated, op, request, stored>>
createVars == <<op, request, stored>>
deleteVars == <<protect, pending, inflight, begun, live, violated>>

TypeOK ==
  /\ protect \subseteq Roles
  /\ pending \subseteq 1..MaxDeletes
  /\ inflight \subseteq pending
  /\ begun \in 0..MaxDeletes
  /\ live \in BOOLEAN
  /\ violated \in BOOLEAN
  /\ op \in {"none", "open", "admitted", "aborted", "done"}
  /\ request \in {"none", "inflight", "admitted", "gone"}
  /\ stored \in BOOLEAN

Init ==
  /\ protect = {}
  /\ pending = {}
  /\ inflight = {}
  /\ begun = 0
  /\ live = TRUE
  /\ violated = FALSE
  /\ op = "none"
  /\ request = "none"
  /\ stored = FALSE

\* The prune records a DELETE (journal update, conditional on protection).
Begin ==
  /\ begun < MaxDeletes
  /\ live
  /\ CheckProtectOnBegin => protect = {}
  /\ begun' = begun + 1
  /\ pending' = pending \cup {begun + 1}
  /\ inflight' = inflight \cup {begun + 1}
  /\ UNCHANGED <<protect, live, violated>>
  /\ UNCHANGED createVars

\* A recorded DELETE reaches the API server, now or after a pause.
Land(a) ==
  /\ a \in inflight
  /\ inflight' = inflight \ {a}
  /\ violated' = (violated \/ (live /\ protect # {}))
  /\ live' = FALSE
  /\ UNCHANGED <<protect, pending, begun>>
  /\ UNCHANGED createVars

\* The process dies before sending: the request never goes out, the record
\* stays pending (nothing ends it without evidence).
Abandon(a) ==
  /\ a \in inflight
  /\ inflight' = inflight \ {a}
  /\ UNCHANGED <<protect, pending, begun, live, violated>>
  /\ UNCHANGED createVars

\* Evidence ends an attempt: the audit log shows its answer, or the object is
\* gone. Only an attempt no longer in flight can end.
Complete(a) ==
  /\ a \in pending \ inflight
  /\ pending' = pending \ {a}
  /\ UNCHANGED <<protect, inflight, begun, live, violated>>
  /\ UNCHANGED createVars

\* The controller protects the object (journal update, conditional on no
\* pending DELETE of it).
Serve(r) ==
  /\ live
  /\ CheckPendingOnServe => pending = {}
  /\ protect' = protect \cup {r}
  /\ UNCHANGED <<pending, inflight, begun, live, violated>>
  /\ UNCHANGED createVars

Retire(r) ==
  /\ r \in protect
  /\ protect' = protect \ {r}
  /\ UNCHANGED <<pending, inflight, begun, live, violated>>
  /\ UNCHANGED createVars

\* The operator records the CREATE and sends it (or dies before sending).
CreateBegin ==
  /\ op = "none"
  /\ op' = "open"
  /\ request' = "inflight"
  /\ UNCHANGED <<stored>> /\ UNCHANGED deleteVars

\* The process dies before the send, or the request is lost on the way.
CreateLost ==
  /\ request = "inflight"
  /\ request' = "gone"
  /\ UNCHANGED <<op, stored>> /\ UNCHANGED deleteVars

\* The webhook admits the request: conditional update from open to admitted.
Admit ==
  /\ request = "inflight"
  /\ CheckOpenOnAdmit => op = "open"
  /\ op' = IF op = "open" THEN "admitted" ELSE op
  /\ request' = "admitted"
  /\ UNCHANGED <<stored>> /\ UNCHANGED deleteVars

\* The webhook denies a request whose operation is not open.
Deny ==
  /\ request = "inflight"
  /\ CheckOpenOnAdmit
  /\ op # "open"
  /\ request' = "gone"
  /\ UNCHANGED <<op, stored>> /\ UNCHANGED deleteVars

\* After admission the API server stores the object, or another validation
\* (a later webhook, a quota, a name already taken) refuses it.
Store ==
  /\ request = "admitted"
  /\ request' = "gone"
  /\ stored' = TRUE
  /\ UNCHANGED <<op>> /\ UNCHANGED deleteVars

Refuse ==
  /\ request = "admitted"
  /\ request' = "gone"
  /\ UNCHANGED <<op, stored>> /\ UNCHANGED deleteVars

\* Recovery without proof: conditional update from open to aborted.
Abort ==
  /\ op \in {"open", "admitted"}
  /\ ConditionalAbort => op = "open"
  /\ op' = "aborted"
  /\ UNCHANGED <<request, stored>> /\ UNCHANGED deleteVars

\* An admitted operation ends on its terminal evidence, once the request is
\* answered.
CreateEnd ==
  /\ op = "admitted"
  /\ request = "gone"
  /\ op' = "done"
  /\ UNCHANGED <<request, stored>> /\ UNCHANGED deleteVars

Next ==
  \/ CreateBegin \/ CreateLost \/ Admit \/ Deny \/ Store \/ Refuse \/ Abort \/ CreateEnd
  \/ Begin
  \/ \E a \in 1..MaxDeletes : Land(a) \/ Abandon(a) \/ Complete(a)
  \/ \E r \in Roles : Serve(r) \/ Retire(r)

Spec == Init /\ [][Next]_vars

NeverDeletedWhileProtected == ~violated

NeverStoredAfterAbort == op = "aborted" => ~stored
=============================================================================
