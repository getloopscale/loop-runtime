--------------------------- MODULE SourceObjects ---------------------------
(***************************************************************************)
(* The source archive objects of one tenant and one digest (#1072):       *)
(* publishes, the collector, the reconciler and a team deletion, with the  *)
(* object store outside the database.                                      *)
(*                                                                         *)
(* Every database step runs in one transaction under the archive's lock    *)
(* (and a publish under the tenant's key share lock, which a team deletion *)
(* waits for), so each is one atomic action here. What is not atomic is   *)
(* the object store: a transaction whose database connection drops while  *)
(* its PUT or DELETE is in flight is rolled back, and the request may      *)
(* still land at any later time (PutLands, DeleteLands). A process paused  *)
(* between its two transactions, or between steps of the reconciler, is   *)
(* any interleaving of the actions below.                                  *)
(*                                                                         *)
(* An object is named by the publish attempt that wrote it               *)
(* (<tenant>/source/sha256/<digest>/<publication_id>.tar.gz). With         *)
(* KeyPerAttempt FALSE every attempt writes the same key, as before.      *)
(***************************************************************************)
EXTENDS FiniteSets, TLC

CONSTANTS
    Refs,           \* source references of the digest (an upload id, a commit)
    Attempts,       \* publish attempt ids; each is used at most once
    KeyPerAttempt,  \* an object key per attempt (FALSE: one key per digest)
    LiveCheck,      \* a write checks that its attempt and reference are still there
    ResolveAfterBuild \* a submit resolves the reference again once its build row exists

None == "none"
Unready == "unready"
\* The object an attempt writes.
Obj(a) == IF KeyPerAttempt THEN a ELSE "digest"
Objects == {Obj(a) : a \in Attempts}

VARIABLES
    tenant,     \* "live" or "gone"
    ref,        \* ref[r]: None, Unready, or the object it resolves to
    pubs,       \* pubs[a]: the reference attempt a reserved, while its row exists
    used,       \* attempts already reserved once
    queue,      \* objects whose removal is queued
    store,      \* objects in the bucket
    putFlight,  \* objects a PUT was sent for by a transaction that was lost
    delFlight,  \* objects a DELETE was sent for by a transaction that was lost
    lost,       \* objects ever written by a lost PUT: only the reconciler accounts for them
    submit,     \* submit[r]: the object a build submission of r resolved, or None
    builds,     \* references a build names; the collector keeps their archive
    workflows   \* objects a submitted workflow downloads

vars == <<tenant, ref, pubs, used, queue, store, putFlight, delFlight, lost, submit, builds, workflows>>
sub == <<submit, builds, workflows>>

Ready(r) == ref[r] \in Objects
Pending == DOMAIN pubs
Referenced(o) == \E r \in Refs : ref[r] = o
\* What keeps an object: a reference to it, an attempt that writes it, a queued removal.
Accounted(o) == Referenced(o) \/ (\E a \in Pending : Obj(a) = o) \/ o \in queue

Init ==
    /\ tenant = "live"
    /\ ref = [r \in Refs |-> None]
    /\ pubs = [a \in {} |-> None]
    /\ used = {}
    /\ queue = {} /\ store = {} /\ putFlight = {} /\ delFlight = {} /\ lost = {}
    /\ submit = [r \in Refs |-> None] /\ builds = {} /\ workflows = {}

Drop(f, a) == [x \in DOMAIN f \ {a} |-> f[x]]

\* Reserve: the reference recorded (kept if there) and one attempt row.
Reserve(r, a) ==
    /\ tenant = "live" /\ a \notin used
    /\ ref' = IF ref[r] = None THEN [ref EXCEPT ![r] = Unready] ELSE ref
    /\ pubs' = pubs @@ (a :> r)
    /\ used' = used \cup {a}
    /\ UNCHANGED <<tenant, queue, store, putFlight, delFlight, lost>> /\ UNCHANGED sub

\* The attempt a's write would confirm r with object o; the write of an attempt
\* whose row or reference is gone is what LiveCheck stops.
WriteAllowed(a) == tenant = "live" /\ a \in used /\ (LiveCheck => a \in Pending)
RefOf(a) == IF a \in Pending THEN pubs[a] ELSE CHOOSE r \in Refs : TRUE

\* Write, committed: a reference already resolvable stores nothing; one whose
\* archive another reference resolves reuses that object; otherwise the object
\* is stored and the reference confirmed. The attempt row goes.
Write(a) ==
    LET r == RefOf(a) IN
    /\ WriteAllowed(a)
    /\ ref[r] # None
    /\ \/ /\ Ready(r)
          /\ UNCHANGED <<ref, store>>
       \/ /\ ~Ready(r) /\ \E s \in Refs : Ready(s)
          /\ \E s \in Refs : Ready(s) /\ ref' = [ref EXCEPT ![r] = ref[s]]
          /\ UNCHANGED store
       \/ /\ ~Ready(r) /\ ~\E s \in Refs : Ready(s)
          /\ store' = store \cup {Obj(a)}
          /\ ref' = [ref EXCEPT ![r] = Obj(a)]
    /\ pubs' = Drop(pubs, a)
    /\ UNCHANGED <<tenant, used, queue, putFlight, delFlight, lost>> /\ UNCHANGED sub

\* Write whose reference vanished under it: the object is stored and the
\* confirmation finds no row, so the transaction fails after the PUT.
WriteFindsNoReference(a) ==
    LET r == RefOf(a) IN
    /\ WriteAllowed(a)
    /\ ref[r] = None
    /\ store' = store \cup {Obj(a)}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, putFlight, delFlight, lost>> /\ UNCHANGED sub

\* Write whose connection drops with the PUT in flight: everything rolls back.
WriteLost(a) ==
    LET r == RefOf(a) IN
    /\ WriteAllowed(a)
    /\ ref[r] # None /\ ~Ready(r) /\ ~\E s \in Refs : Ready(s)
    /\ putFlight' = putFlight \cup {Obj(a)}
    /\ lost' = lost \cup {Obj(a)}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, delFlight>> /\ UNCHANGED sub

PutLands(o) ==
    /\ o \in putFlight
    /\ store' = store \cup {o} /\ putFlight' = putFlight \ {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, delFlight, lost>> /\ UNCHANGED sub

\* A build submission: resolves r (Lookup), records the build row, then submits
\* the workflow with the object it resolves again (ResolveAfterBuild) or the one
\* it resolved first. A reference gone by then fails the build.
Resolve(r) ==
    /\ Ready(r) /\ submit[r] = None
    /\ submit' = [submit EXCEPT ![r] = ref[r]]
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, delFlight, lost, builds, workflows>>

RecordBuild(r) ==
    /\ submit[r] # None /\ r \notin builds
    /\ builds' = builds \cup {r}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, delFlight, lost, submit, workflows>>

SubmitWorkflow(r) ==
    /\ r \in builds /\ submit[r] # None
    /\ IF ResolveAfterBuild
       THEN workflows' = IF Ready(r) THEN workflows \cup {ref[r]} ELSE workflows
       ELSE workflows' = workflows \cup {submit[r]}
    /\ submit' = [submit EXCEPT ![r] = None]
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, delFlight, lost, builds>>

\* The collector: every reference of the archive goes (and their attempts, by
\* cascade), and the removal of their objects is queued, in one transaction.
Collect ==
    /\ \E r \in Refs : ref[r] # None
    /\ builds = {}
    /\ ref' = [r \in Refs |-> None]
    /\ queue' = queue \cup {ref[r] : r \in {s \in Refs : Ready(s)}} \cup {Obj(a) : a \in Pending}
    /\ pubs' = [a \in {} |-> None]
    /\ UNCHANGED <<tenant, used, store, putFlight, delFlight, lost>> /\ UNCHANGED sub

\* A team deletion: the same, for the whole tenant, which is gone after it.
DeleteTeam ==
    /\ tenant = "live"
    /\ tenant' = "gone"
    /\ ref' = [r \in Refs |-> None]
    /\ queue' = queue \cup {ref[r] : r \in {s \in Refs : Ready(s)}} \cup {Obj(a) : a \in Pending}
    /\ pubs' = [a \in {} |-> None]
    /\ UNCHANGED <<used, store, putFlight, delFlight, lost>> /\ UNCHANGED sub

\* The collector finishes a queued removal: the object is removed and the queue
\* row deleted. A queued object that a reference or an attempt names is refused,
\* with both kept; QueuedNeverNamed says that never happens.
Named(o) == Referenced(o) \/ \E a \in Pending : Obj(a) = o
FinishRemoval(o) ==
    /\ o \in queue /\ ~Named(o)
    /\ store' = store \ {o}
    /\ queue' = queue \ {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, putFlight, delFlight, lost>> /\ UNCHANGED sub

FinishRemovalLost(o) ==
    /\ o \in queue /\ ~Named(o)
    /\ delFlight' = delFlight \cup {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, lost>> /\ UNCHANGED sub

\* The reconciler drops an attempt it finds old, with its reference if that
\* never became resolvable and no other attempt is on it.
Abandon(a) ==
    LET r == pubs[a] IN
    /\ a \in Pending
    /\ pubs' = Drop(pubs, a)
    /\ ref' = IF ref[r] = Unready /\ ~\E b \in Pending \ {a} : pubs[b] = r
              THEN [ref EXCEPT ![r] = None] ELSE ref
    /\ UNCHANGED <<tenant, used, queue, store, putFlight, delFlight, lost>> /\ UNCHANGED sub

\* The reconciler removes, under the lock, an object nothing accounts for.
RemoveOrphan(o) ==
    /\ o \in store /\ ~Accounted(o)
    /\ store' = store \ {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, putFlight, delFlight, lost>> /\ UNCHANGED sub

RemoveOrphanLost(o) ==
    /\ o \in store /\ ~Accounted(o)
    /\ delFlight' = delFlight \cup {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, lost>> /\ UNCHANGED sub

DeleteLands(o) ==
    /\ o \in delFlight
    /\ store' = store \ {o} /\ delFlight' = delFlight \ {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, putFlight, lost>> /\ UNCHANGED sub

Next ==
    \/ \E r \in Refs, a \in Attempts : Reserve(r, a)
    \/ \E a \in Attempts : Write(a) \/ WriteFindsNoReference(a) \/ WriteLost(a)
    \/ \E a \in Pending : Abandon(a)
    \/ \E r \in Refs : Resolve(r) \/ RecordBuild(r) \/ SubmitWorkflow(r)
    \/ Collect \/ DeleteTeam
    \/ \E o \in Objects : FinishRemoval(o) \/ FinishRemovalLost(o) \/ RemoveOrphan(o)
                          \/ RemoveOrphanLost(o) \/ PutLands(o) \/ DeleteLands(o)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ tenant \in {"live", "gone"}
    /\ \A r \in Refs : ref[r] \in {None, Unready} \cup Objects
    /\ DOMAIN pubs \subseteq used /\ used \subseteq Attempts
    /\ queue \subseteq Objects /\ store \subseteq Objects

\* A resolvable reference names an object that is stored, and so does every
\* submitted workflow while the tenant lives: what a build downloads exists.
ReferenceIntact == \A r \in Refs : Ready(r) => ref[r] \in store
WorkflowSourceIntact == tenant = "live" => workflows \subseteq store

\* A removal, once queued, is for an object nothing will name again: no attempt
\* reuses an id, and a write reuses only the object of a resolvable reference.
QueuedNeverNamed == \A o \in queue : ~Named(o)

\* An object no reference, attempt or queued removal accounts for was written by a
\* PUT whose transaction was lost; the reconciler is the only thing that finds it.
OnlyLostWritesUnaccounted == \A o \in store : Accounted(o) \/ o \in lost
=============================================================================
