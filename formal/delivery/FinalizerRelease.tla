--------------------------- MODULE FinalizerRelease ---------------------------
(***************************************************************************)
(* The cell operator's removal of a finalizer that names no attempt        *)
(* (#1528).                                                                *)
(*                                                                         *)
(* A replica of generation 1 (the stale leader) sends removals; the leader  *)
(* of generation 2 takes over (Advance) and reuses the ownership root,      *)
(* which needs the root's finalizer kept. The barrier's webhook admits a    *)
(* removal and the API server stores it later, or not at all. A removal    *)
(* that names an attempt goes through Admit: the record must be open and   *)
(* at the request's generation, and the attempt stays pending until its    *)
(* write ends. The hold of a namespace is a RoleBinding of one name; the   *)
(* deletion may create it again under a new UID, and the operator releases *)
(* a hold only once its UID is on record as released.                     *)
(*                                                                         *)
(* Design "G" admits a removal with no attempt for the record's current   *)
(* generation. Design "M" admits it only for a hold whose UID the drained  *)
(* record holds as released, a condition no later write makes false.      *)
(* "M-without-uid" is M taking any release on record for the hold's.      *)
(*                                                                         *)
(* A namespace created for cleanup carries a hold of its own, "hc". The    *)
(* operator marks the namespace for cleanup on the record, only while it   *)
(* is closing, before it creates it; any other user may create one with    *)
(* the cleanup label too (Forge), which the cell's admission policy        *)
(* refuses since #1998 but the barrier does not rely on. M releases hc     *)
(* with no attempt once its namespace is marked on the record, in any     *)
(* phase: the mark is never taken back. "M-cleanup-by-label" releases it   *)
(* on the label alone.                                                     *)
(***************************************************************************)

CONSTANT Design

Holds == {"h1", "h2"}
Objects == {"root"} \cup Holds
\* A request of the stale replica: the object it removes the finalizer of, and
\* whether it names an attempt. The hold is touched only once the record is
\* closed, where no attempt is admitted, so its removals name none.
Requests == {[obj |-> "root", attempt |-> a] : a \in BOOLEAN}
            \cup {[obj |-> h, attempt |-> FALSE] : h \in Holds \cup {"hc"}}

VARIABLES recGen, phase, pending, sent, inflight, admitted,
          rootFin, reused, hold, released, cleanup, holdC

vars == <<recGen, phase, pending, sent, inflight, admitted,
          rootFin, reused, hold, released, cleanup, holdC>>

TypeOK ==
    /\ recGen \in {1, 2}
    /\ phase \in {"Open", "Closing"}
    /\ pending \subseteq Requests
    /\ sent \subseteq Requests /\ inflight \subseteq sent /\ admitted \subseteq sent
    /\ rootFin \in BOOLEAN /\ reused \in BOOLEAN
    /\ hold \in [Holds -> {"absent", "held", "gone"}]
    /\ released \subseteq Holds
    /\ cleanup \in BOOLEAN /\ holdC \in {"absent", "held", "gone"}

Init ==
    /\ recGen = 1 /\ phase = "Open" /\ pending = {}
    /\ sent = {} /\ inflight = {} /\ admitted = {}
    /\ rootFin = TRUE /\ reused = FALSE
    /\ hold = [h \in Holds |-> IF h = "h1" THEN "held" ELSE "absent"]
    /\ released = {}
    /\ cleanup = FALSE /\ holdC = "absent"

Drained == phase = "Closing" /\ pending = {}

\* What the webhook admits of a request of generation 1, on the record it reads.
Admits(r) ==
    IF r.attempt THEN phase = "Open" /\ recGen = 1
    ELSE IF r.obj = "hc"
    THEN CASE Design = "G" -> recGen = 1
           [] Design \in {"M", "M-without-uid"} -> cleanup
           [] Design = "M-cleanup-by-label" -> TRUE
    ELSE CASE Design = "G" -> recGen = 1
           [] Design \in {"M", "M-cleanup-by-label"} -> r.obj \in Holds /\ Drained /\ r.obj \in released
           [] Design = "M-without-uid" -> r.obj \in Holds /\ Drained /\ released # {}

Send(r) ==
    /\ r \notin sent
    /\ sent' = sent \cup {r} /\ inflight' = inflight \cup {r}
    /\ UNCHANGED <<recGen, phase, pending, admitted, rootFin, reused, hold, released, cleanup, holdC>>

Webhook(r) ==
    /\ r \in inflight
    /\ inflight' = inflight \ {r}
    /\ IF Admits(r)
         THEN /\ admitted' = admitted \cup {r}
              /\ pending' = IF r.attempt THEN pending \cup {r} ELSE pending
         ELSE UNCHANGED <<admitted, pending>>
    /\ UNCHANGED <<recGen, phase, sent, rootFin, reused, hold, released, cleanup, holdC>>

\* The API server stores an admitted removal; an update is conditional on the
\* UID it read, so it only removes the finalizer of the object it names.
Store(r) ==
    /\ r \in admitted
    /\ admitted' = admitted \ {r} /\ pending' = pending \ {r}
    /\ CASE r.obj = "root" -> /\ rootFin' = FALSE /\ UNCHANGED <<hold, holdC>>
          [] r.obj = "hc" -> /\ holdC' = IF holdC = "held" THEN "gone" ELSE holdC
                             /\ UNCHANGED <<rootFin, hold>>
          [] OTHER -> /\ hold' = IF hold[r.obj] = "held" THEN [hold EXCEPT ![r.obj] = "gone"] ELSE hold
                      /\ UNCHANGED <<rootFin, holdC>>
    /\ UNCHANGED <<recGen, phase, sent, inflight, reused, released, cleanup>>

\* The write ends without effect (a conflict, a refusal of the API server);
\* its attempt leaves the record on that answer.
Fail(r) ==
    /\ r \in admitted
    /\ admitted' = admitted \ {r} /\ pending' = pending \ {r}
    /\ UNCHANGED <<recGen, phase, sent, inflight, rootFin, reused, hold, released, cleanup, holdC>>

Advance ==
    /\ recGen = 1 /\ recGen' = 2
    /\ UNCHANGED <<phase, pending, sent, inflight, admitted, rootFin, reused, hold, released, cleanup, holdC>>

\* The new leader reuses the root only on an open record with nothing pending,
\* and only while the root keeps its finalizer.
Reuse ==
    /\ recGen = 2 /\ phase = "Open" /\ pending = {} /\ rootFin /\ ~reused
    /\ reused' = TRUE
    /\ UNCHANGED <<recGen, phase, pending, sent, inflight, admitted, rootFin, hold, released, cleanup, holdC>>

Close ==
    /\ phase = "Open" /\ phase' = "Closing"
    /\ UNCHANGED <<recGen, pending, sent, inflight, admitted, rootFin, reused, hold, released, cleanup, holdC>>

MarkReleased(h) ==
    /\ Drained /\ hold[h] = "held" /\ h \notin released
    /\ released' = released \cup {h}
    /\ UNCHANGED <<recGen, phase, pending, sent, inflight, admitted, rootFin, reused, hold, cleanup, holdC>>

\* The released hold is gone and the deletion creates it again, same name, new UID.
Recreate ==
    /\ hold["h1"] = "gone" /\ hold["h2"] = "absent"
    /\ hold' = [hold EXCEPT !["h2"] = "held"]
    /\ UNCHANGED <<recGen, phase, pending, sent, inflight, admitted, rootFin, reused, released, cleanup, holdC>>

\* The operator marks a namespace for cleanup on the record, only while it is
\* closing, then creates it with its hold.
CreateCleanup ==
    /\ phase = "Closing" /\ holdC = "absent"
    /\ cleanup' = TRUE /\ holdC' = "held"
    /\ UNCHANGED <<recGen, phase, pending, sent, inflight, admitted, rootFin, reused, hold, released>>

\* Another user creates a namespace with the cleanup label and the hold, which
\* the record does not mark.
Forge ==
    /\ holdC = "absent" /\ ~cleanup
    /\ holdC' = "held"
    /\ UNCHANGED <<recGen, phase, pending, sent, inflight, admitted, rootFin, reused, hold, released, cleanup>>

Next ==
    \/ \E r \in Requests : Send(r) \/ Webhook(r) \/ Store(r) \/ Fail(r)
    \/ Advance \/ Reuse \/ Close \/ Recreate \/ CreateCleanup \/ Forge
    \/ \E h \in Holds : MarkReleased(h)

Spec == Init /\ [][Next]_vars

\* A root the current leader reused keeps its finalizer.
RootKept == reused => rootFin
\* A hold loses its finalizer only once its own UID is on record as released.
HoldReleasedOnRecord == \A h \in Holds : hold[h] = "gone" => h \in released
\* The hold of a namespace for cleanup loses its finalizer only once the record
\* marks the namespace for cleanup.
CleanupHoldMarkedOnRecord == holdC = "gone" => cleanup
==============================================================================
