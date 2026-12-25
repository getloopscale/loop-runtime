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
(*                                                                         *)
(* Two steps are not one transaction. A team deletion locks the tenant,   *)
(* queues its objects and commits later; until then its queue rows are     *)
(* seen by nobody, and only what takes the tenant's lock waits for it      *)
(* (DeleteTeamBegin, DeleteTeamCommit). The reconciler reads a page of     *)
(* objects without locks and keeps the unaccounted ones as candidates,    *)
(* then removes each under its archive's lock, checking it again           *)
(* (OrphanCandidate, RemoveOrphan).                                        *)
(***************************************************************************)
EXTENDS FiniteSets, TLC

CONSTANTS
    Refs,           \* source references of the digest (an upload id, a commit)
    Attempts,       \* publish attempt ids; each is used at most once
    KeyPerAttempt,  \* an object key per attempt (FALSE: one key per digest)
    LiveCheck,      \* a write checks that its attempt and reference are still there
    RecheckOrphan,  \* the reconciler checks a candidate again under the archive's lock
    OrphanLocksTenant, \* the reconciler's removal takes the tenant's key share lock first
    ResolveAfterBuild \* a submit resolves the reference again once its build row exists

None == "none"
Unready == "unready"
\* The object an attempt writes.
Obj(a) == IF KeyPerAttempt THEN a ELSE "digest"
Objects == {Obj(a) : a \in Attempts}

\* Attempts and references are interchangeable: no action orders them or
\* picks one by name, so permuting either set maps a behavior to a behavior.
\* The deep profile checks the invariants modulo these permutations.
Symmetry == Permutations(Attempts) \cup Permutations(Refs)

VARIABLES
    tenant,     \* "live" or "gone"
    deleting,   \* a team deletion holds the tenant's lock and has not committed
    teamQueue,  \* the objects that deletion queued, seen by nobody before its commit
    ref,        \* ref[r]: None, Unready, or the object it resolves to
    pubs,       \* pubs[a]: the reference attempt a reserved, while its row exists
    used,       \* attempts already reserved once
    bound,      \* bound[a]: the reference attempt a was reserved for, kept after its row goes
    queue,      \* objects whose removal is queued
    store,      \* objects in the bucket
    putFlight,  \* objects a PUT was sent for by a transaction that was lost
    delFlight,  \* objects a DELETE was sent for by a transaction that was lost
    lost,       \* objects ever written by a lost PUT: only the reconciler accounts for them
    failed,     \* objects stored by a write whose transaction failed after its PUT
    candidates, \* objects the reconciler read as unaccounted, not yet removed
    orphanTook, \* objects the reconciler decided to remove while a team deletion queued them
    orphanFlight, \* the objects of delFlight whose DELETE the reconciler sent
    lateOnQueued, \* objects a lost reconciler DELETE removed after their removal was queued
    submit,     \* submit[r]: the object a build submission of r resolved, or None
    builds,     \* references a build names; the collector keeps their archive
    workflows   \* objects a submitted workflow downloads

vars == <<tenant, deleting, teamQueue, ref, pubs, used, bound, queue, store, putFlight, delFlight, lost,
          failed, candidates, orphanTook, orphanFlight, lateOnQueued, submit, builds, workflows>>
\* What the reconciler's and the team deletion's own steps leave alone.
rec == <<deleting, teamQueue, bound, failed, candidates, orphanTook, orphanFlight, lateOnQueued>>
late == <<orphanFlight, lateOnQueued>>
sub == <<submit, builds, workflows>>

Ready(r) == ref[r] \in Objects
Pending == DOMAIN pubs
Referenced(o) == \E r \in Refs : ref[r] = o
\* What keeps an object: a reference to it, an attempt that writes it, a queued removal.
Accounted(o) == Referenced(o) \/ (\E a \in Pending : Obj(a) = o) \/ o \in queue

Init ==
    /\ tenant = "live" /\ deleting = FALSE /\ teamQueue = {}
    /\ ref = [r \in Refs |-> None]
    /\ pubs = [a \in {} |-> None]
    /\ used = {} /\ bound = [a \in {} |-> None]
    /\ queue = {} /\ store = {} /\ putFlight = {} /\ delFlight = {} /\ lost = {}
    /\ failed = {} /\ candidates = {} /\ orphanTook = {} /\ orphanFlight = {} /\ lateOnQueued = {}
    /\ submit = [r \in Refs |-> None] /\ builds = {} /\ workflows = {}

Drop(f, a) == [x \in DOMAIN f \ {a} |-> f[x]]

\* Reserve: the reference recorded (kept if there) and one attempt row.
Reserve(r, a) ==
    /\ tenant = "live" /\ ~deleting /\ a \notin used
    /\ ref' = IF ref[r] = None THEN [ref EXCEPT ![r] = Unready] ELSE ref
    /\ pubs' = pubs @@ (a :> r)
    /\ used' = used \cup {a}
    /\ bound' = bound @@ (a :> r)
    /\ UNCHANGED <<tenant, deleting, teamQueue, queue, store, putFlight, delFlight, lost, failed, candidates, orphanTook>>
    /\ UNCHANGED sub /\ UNCHANGED late

\* A write takes the tenant's lock, so it waits for a team deletion. The write
\* of an attempt whose row is gone is what LiveCheck stops. Its reference is
\* the one it was reserved for, even when the row is gone: the write reads that
\* reference before its PUT, and one that is gone fails the write there, with
\* nothing stored (no action: the state does not change). The reference may
\* exist again, recorded by another attempt.
WriteAllowed(a) == tenant = "live" /\ ~deleting /\ a \in used /\ (LiveCheck => a \in Pending)
RefOf(a) == bound[a]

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
    /\ UNCHANGED <<tenant, used, queue, putFlight, delFlight, lost>> /\ UNCHANGED rec /\ UNCHANGED sub

\* Write that read its reference, stored its object and then failed (the
\* confirmation or the commit returned an error): the transaction rolls back
\* with the object stored, which only the attempt's row accounts for.
WriteFailsAfterPut(a) ==
    LET r == RefOf(a) IN
    /\ WriteAllowed(a)
    /\ ref[r] # None /\ ~Ready(r) /\ ~\E s \in Refs : Ready(s)
    /\ store' = store \cup {Obj(a)}
    /\ failed' = failed \cup {Obj(a)}
    /\ UNCHANGED <<tenant, deleting, teamQueue, ref, pubs, used, bound, queue, putFlight, delFlight, lost, candidates, orphanTook>>
    /\ UNCHANGED sub /\ UNCHANGED late

\* Write whose connection drops with the PUT in flight: everything rolls back.
WriteLost(a) ==
    LET r == RefOf(a) IN
    /\ WriteAllowed(a)
    /\ ref[r] # None /\ ~Ready(r) /\ ~\E s \in Refs : Ready(s)
    /\ putFlight' = putFlight \cup {Obj(a)}
    /\ lost' = lost \cup {Obj(a)}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, delFlight>> /\ UNCHANGED rec /\ UNCHANGED sub

PutLands(o) ==
    /\ o \in putFlight
    /\ store' = store \cup {o} /\ putFlight' = putFlight \ {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, delFlight, lost>> /\ UNCHANGED rec /\ UNCHANGED sub

\* A build submission: resolves r (Lookup), records the build row, then submits
\* the workflow with the object it resolves again (ResolveAfterBuild) or the one
\* it resolved first. A reference gone by then fails the build.
Resolve(r) ==
    /\ Ready(r) /\ submit[r] = None
    /\ submit' = [submit EXCEPT ![r] = ref[r]]
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, delFlight, lost, builds, workflows>> /\ UNCHANGED rec

RecordBuild(r) ==
    /\ submit[r] # None /\ r \notin builds
    /\ builds' = builds \cup {r}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, delFlight, lost, submit, workflows>> /\ UNCHANGED rec

SubmitWorkflow(r) ==
    /\ r \in builds /\ submit[r] # None
    /\ IF ResolveAfterBuild
       THEN workflows' = IF Ready(r) THEN workflows \cup {ref[r]} ELSE workflows
       ELSE workflows' = workflows \cup {submit[r]}
    /\ submit' = [submit EXCEPT ![r] = None]
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, delFlight, lost, builds>> /\ UNCHANGED rec

\* The collector: every reference of the archive goes (and their attempts, by
\* cascade), and the removal of their objects is queued, in one transaction.
Collect ==
    /\ ~deleting
    /\ \E r \in Refs : ref[r] # None
    /\ builds = {}
    /\ ref' = [r \in Refs |-> None]
    /\ queue' = queue \cup {ref[r] : r \in {s \in Refs : Ready(s)}} \cup {Obj(a) : a \in Pending}
    /\ pubs' = [a \in {} |-> None]
    /\ UNCHANGED <<tenant, used, store, putFlight, delFlight, lost>> /\ UNCHANGED rec /\ UNCHANGED sub

\* A team deletion, in two steps. It locks the tenant and queues the objects of
\* the team's references and attempts in its own transaction, which nobody else
\* sees yet; publishes and collections wait for the tenant's lock, but a
\* reconciler dropping an attempt takes only the archive's lock and goes on.
DeleteTeamBegin ==
    /\ tenant = "live" /\ ~deleting
    /\ deleting' = TRUE
    /\ teamQueue' = {ref[r] : r \in {s \in Refs : Ready(s)}} \cup {Obj(a) : a \in Pending}
    /\ UNCHANGED <<tenant, ref, pubs, used, bound, queue, store, putFlight, delFlight, lost, failed, candidates, orphanTook>>
    /\ UNCHANGED sub /\ UNCHANGED late

\* It commits: its queue rows appear, and the tenant, its references and
\* attempts are gone.
DeleteTeamCommit ==
    /\ deleting
    /\ deleting' = FALSE /\ teamQueue' = {}
    /\ tenant' = "gone"
    /\ ref' = [r \in Refs |-> None]
    /\ queue' = queue \cup teamQueue
    /\ pubs' = [a \in {} |-> None]
    /\ UNCHANGED <<used, bound, store, putFlight, delFlight, lost, failed, candidates, orphanTook>> /\ UNCHANGED sub /\ UNCHANGED late

\* The collector finishes a queued removal: the object is removed and the queue
\* row deleted. A queued object that a reference or an attempt names is refused,
\* with both kept; QueuedNeverNamed says that never happens.
Named(o) == Referenced(o) \/ \E a \in Pending : Obj(a) = o
FinishRemoval(o) ==
    /\ o \in queue /\ ~Named(o)
    /\ store' = store \ {o}
    /\ queue' = queue \ {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, putFlight, delFlight, lost>> /\ UNCHANGED rec /\ UNCHANGED sub

FinishRemovalLost(o) ==
    /\ o \in queue /\ ~Named(o)
    /\ delFlight' = delFlight \cup {o}
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, store, putFlight, lost>> /\ UNCHANGED rec /\ UNCHANGED sub

\* The reconciler drops an attempt it finds old, with its reference if that
\* never became resolvable and no other attempt is on it.
Abandon(a) ==
    LET r == pubs[a] IN
    /\ a \in Pending
    /\ pubs' = Drop(pubs, a)
    /\ ref' = IF ref[r] = Unready /\ ~\E b \in Pending \ {a} : pubs[b] = r
              THEN [ref EXCEPT ![r] = None] ELSE ref
    /\ UNCHANGED <<tenant, used, queue, store, putFlight, delFlight, lost>> /\ UNCHANGED rec /\ UNCHANGED sub

\* The reconciler reads a page of objects without locks and keeps, as
\* candidates, the stored ones nothing it can see accounts for: a team
\* deletion's uncommitted queue rows are not seen.
OrphanCandidate(o) ==
    /\ o \in store /\ ~Accounted(o) /\ o \notin candidates
    /\ candidates' = candidates \cup {o}
    /\ UNCHANGED <<tenant, deleting, teamQueue, ref, pubs, used, bound, queue, store, putFlight, delFlight, lost, failed, orphanTook>>
    /\ UNCHANGED sub /\ UNCHANGED late

\* Under the archive's lock it checks a candidate again (RecheckOrphan) and
\* removes it if nothing accounts for it; a candidate something accounts for
\* now is left alone.
OrphanStillFree(o) == RecheckOrphan => ~Accounted(o)
\* With OrphanLocksTenant the removal first takes the tenant's key share lock,
\* which waits for a team deletion holding the tenant's update lock: it never
\* decides while a deletion's queue rows are uncommitted. Without it, it can
\* remove an object such a deletion is queuing.
OrphanMayDecide(o) == (OrphanLocksTenant => ~deleting)
TakenFromQueue(o) == IF o \in queue \cup teamQueue THEN orphanTook \cup {o} ELSE orphanTook
RemoveOrphan(o) ==
    /\ o \in candidates /\ OrphanStillFree(o) /\ OrphanMayDecide(o)
    /\ store' = store \ {o}
    /\ candidates' = candidates \ {o}
    /\ orphanTook' = TakenFromQueue(o)
    /\ UNCHANGED <<tenant, deleting, teamQueue, ref, pubs, used, bound, queue, putFlight, delFlight, lost, failed>>
    /\ UNCHANGED sub /\ UNCHANGED late

\* The removal's transaction is lost with its DELETE in flight: the locks go,
\* and the DELETE lands later (DeleteLands), maybe after a deletion queued it.
RemoveOrphanLost(o) ==
    /\ o \in candidates /\ OrphanStillFree(o) /\ OrphanMayDecide(o)
    /\ delFlight' = delFlight \cup {o} /\ orphanFlight' = orphanFlight \cup {o}
    /\ candidates' = candidates \ {o}
    /\ orphanTook' = TakenFromQueue(o)
    /\ UNCHANGED <<tenant, deleting, teamQueue, ref, pubs, used, bound, queue, store, putFlight, lost, failed>>
    /\ UNCHANGED sub /\ UNCHANGED lateOnQueued

KeepCandidate(o) ==
    /\ o \in candidates /\ ~OrphanStillFree(o)
    /\ candidates' = candidates \ {o}
    /\ UNCHANGED <<tenant, deleting, teamQueue, ref, pubs, used, bound, queue, store, putFlight, delFlight, lost, failed, orphanTook>>
    /\ UNCHANGED sub /\ UNCHANGED late

\* A lost DELETE lands, with no lock held. One the reconciler sent that lands
\* on an object a deletion queued since is recorded in lateOnQueued, which
\* LateDeleteNeverOnQueue says stays empty.
DeleteLands(o) ==
    /\ o \in delFlight
    /\ store' = store \ {o} /\ delFlight' = delFlight \ {o}
    /\ orphanFlight' = orphanFlight \ {o}
    /\ lateOnQueued' = IF o \in orphanFlight /\ o \in queue THEN lateOnQueued \cup {o} ELSE lateOnQueued
    /\ UNCHANGED <<deleting, teamQueue, bound, failed, candidates, orphanTook>>
    /\ UNCHANGED <<tenant, ref, pubs, used, queue, putFlight, lost>> /\ UNCHANGED sub

Next ==
    \/ \E r \in Refs, a \in Attempts : Reserve(r, a)
    \/ \E a \in Attempts : Write(a) \/ WriteFailsAfterPut(a) \/ WriteLost(a)
    \/ \E a \in Pending : Abandon(a)
    \/ \E r \in Refs : Resolve(r) \/ RecordBuild(r) \/ SubmitWorkflow(r)
    \/ Collect \/ DeleteTeamBegin \/ DeleteTeamCommit
    \/ \E o \in Objects : FinishRemoval(o) \/ FinishRemovalLost(o) \/ OrphanCandidate(o)
                          \/ RemoveOrphan(o) \/ RemoveOrphanLost(o) \/ KeepCandidate(o)
                          \/ PutLands(o) \/ DeleteLands(o)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ tenant \in {"live", "gone"}
    /\ \A r \in Refs : ref[r] \in {None, Unready} \cup Objects
    /\ deleting \in BOOLEAN /\ teamQueue \subseteq Objects
    /\ DOMAIN pubs \subseteq used /\ used \subseteq Attempts /\ DOMAIN bound = used
    /\ \A a \in DOMAIN pubs : pubs[a] = bound[a]
    /\ candidates \subseteq Objects
    /\ queue \subseteq Objects /\ store \subseteq Objects

\* A resolvable reference names an object that is stored, and so does every
\* submitted workflow while the tenant lives: what a build downloads exists.
ReferenceIntact == \A r \in Refs : Ready(r) => ref[r] \in store
WorkflowSourceIntact == tenant = "live" => workflows \subseteq store

\* A removal, once queued, is for an object nothing will name again: no attempt
\* reuses an id, and a write reuses only the object of a resolvable reference.
QueuedNeverNamed == \A o \in queue : ~Named(o)

\* An object no reference, attempt or queued removal accounts for was written by a
\* PUT whose transaction was lost or failed after it; the reconciler is the only
\* thing that finds it.
OnlyLostWritesUnaccounted == \A o \in store : Accounted(o) \/ o \in lost \/ o \in failed

\* A queued removal is the queue's to finish: the reconciler never decides to
\* remove an object whose removal is queued or being queued, even one it read
\* as unaccounted before a team deletion committed the queue row.
QueueOwnsQueued == orphanTook = {}
\* Nor does a DELETE it decided and lost land on an object queued after the
\* decision: a team deletion queues only objects a reference or an attempt
\* names, and nothing names an orphan again.
LateDeleteNeverOnQueue == lateOnQueued = {}
=============================================================================
