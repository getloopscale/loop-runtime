--------------------------- MODULE RestoreRecovery ---------------------------
(***************************************************************************)
(* Postgres restore, old API processes and cell rebuild (phase 8 of #1062, *)
(* plan sections 4.6 and 7, R7 and M4).                                    *)
(*                                                                         *)
(* One environment, one run and one cell location. The API records its    *)
(* decisions in Postgres and sends commands to the cell; the cell keeps    *)
(* durable records of what it admitted (the newest key, the deletion tomb, *)
(* the runs it started and finished). DeliveryProtocol.tla checks the      *)
(* delivery itself; this model keeps only what a restore or a rebuild can  *)
(* undo.                                                                   *)
(*                                                                         *)
(* A restore brings the database back from a backup, then replays the     *)
(* archived history. The history either reaches the newest commit, or has *)
(* a gap that the restore knows of (the replay ends before the newest     *)
(* commit the primary acknowledged); with a gap the database is the       *)
(* backup. The restored database starts a new restore generation in       *)
(* Recovering. The old primary may stay alive with its API processes, so  *)
(* an old timeline (lineage "old") keeps deciding and sending commands.   *)
(*                                                                         *)
(* A rebuild wipes the cell's cluster: every record of the cell is lost.  *)
(* The rebuilt cell enrolls a new identity, and the environment gets a new *)
(* placement epoch on it.                                                  *)
(*                                                                         *)
(* Failure model: every command ever sent stays deliverable to the cell,  *)
(* more than once, in any order; the cell can be unreachable at any time  *)
(* and come back; any actor can stop between two steps. One restore and   *)
(* one rebuild at most (MaxRestores, MaxRebuilds). Not modeled: the       *)
(* operator's child objects (DeliveryProtocol, ApplyDesign), moves to     *)
(* another cell (DeliveryProtocol.Move), time, an admin who enrolls a      *)
(* cell the recovered state does not know.                                 *)
(*                                                                         *)
(* Each Check* constant switches one guard. The safe models set all of    *)
(* them; each mutant clears one and must produce a counterexample.        *)
(* Run every model with formal/delivery/check.sh.                          *)
(***************************************************************************)
EXTENDS Integers, FiniteSets

CONSTANTS
    Runs,           \* run identities (runUUID of section 6.9)
    MaxRev,         \* bound on revisions created by deploys
    MaxRestores,    \* bound on restores
    MaxRebuilds,    \* bound on cell rebuilds
    CheckFence,     \* the cell refuses commands of an older restore generation
    CheckEvidence,  \* recovery ends only after reading the fenced cell's records
    CheckMode,      \* the restored API sends and decides nothing while it recovers
    CheckIdentity,  \* the cell admits only commands addressed to its identity
    CheckRunLost    \* a rebuild ends the runs it lost as lost, never starts them again

RevLimit == MaxRev + 2 * MaxRebuilds + 2
None == "none"

Key(e, r) == [epoch |-> e, rev |-> r]
NoKey == Key(0, 0)
Newer(a, b) == a.epoch > b.epoch \/ (a.epoch = b.epoch /\ a.rev > b.rev)
MaxKey(a, b) == IF Newer(a, b) THEN a ELSE b

\* A run in the database: not started, started, finished, or lost with the
\* cell that ran it (terminal, never started again).
RunStates == {"none", "started", "done", "lost"}

VARIABLES
    db,        \* Postgres of the current timeline
    old,       \* Postgres of the old primary, with its API processes
    oldAlive,  \* the old primary still runs after the restore
    backup,    \* the newest backup of the current timeline
    restores,  \* restores so far
    sent,      \* every command ever sent, by any timeline
    cell,      \* the cell's durable records, lost by a rebuild
    up,        \* the cell is reachable
    jobs,      \* ghost: Jobs created for each run, across every cell instance
    goneEver,  \* ghost: some timeline confirmed the deletion
    doneEver,  \* ghost: runs some timeline confirmed finished
    restored   \* ghost: the database the last restore brought back

vars == <<db, old, oldAlive, backup, restores, sent, cell, up, jobs, goneEver, doneEver, restored>>

\* gen: restore generation; inc: the cell identity the database authorizes;
\* mode: Serving, Recovering (after a restore) or RecoveryRequired.
Db(g, e, r, inc, del, gone, runs, mode) ==
    [gen |-> g, epoch |-> e, rev |-> r, inc |-> inc, deleting |-> del, gone |-> gone,
     runs |-> runs, mode |-> mode]

\* inc: identity of this cell instance; fence: newest restore generation it
\* knows; cr: key of the EnvironmentRelease, NoKey when absent; seen: newest key
\* admitted; tomb: newest deletion key.
NewCell(inc, fence) ==
    [inc |-> inc, fence |-> fence, cr |-> NoKey, seen |-> NoKey, tomb |-> NoKey,
     started |-> {}, done |-> {}]

Cmd(kind, d, k, run) ==
    [kind |-> kind, epoch |-> k.epoch, rev |-> k.rev, run |-> run, inc |-> d.inc, gen |-> d.gen]

DbKey(d) == Key(d.epoch, d.rev)

Init ==
    /\ db = Db(1, 1, 1, 1, FALSE, FALSE, [r \in Runs |-> "none"], "Serving")
    /\ old = db
    /\ oldAlive = FALSE
    /\ backup = db
    /\ restores = 0
    /\ sent = {Cmd("apply", db, Key(1, 1), None)}
    /\ cell = NewCell(1, 1)
    /\ up = TRUE
    /\ jobs = [r \in Runs |-> 0]
    /\ goneEver = FALSE
    /\ doneEver = {}
    /\ restored = db

-----------------------------------------------------------------------------
(* API actions of a timeline: L = "cur" is the current database, L = "old" *)
(* the old primary that a restore left alive. Each runs in one transaction. *)

D(L) == IF L = "cur" THEN db ELSE old
SetD(L, x) == (IF L = "cur" THEN db' = x /\ UNCHANGED old ELSE old' = x /\ UNCHANGED db)
               /\ UNCHANGED oldAlive

\* The current timeline acts only while Serving; the old one does not know it
\* was replaced.
Acts(L) == IF L = "cur" THEN (CheckMode => db.mode = "Serving") ELSE oldAlive

\* The API reaches the cell only through the identity it authorizes, and a
\* fenced cell talks to no older generation, reports included.
Reaches(d) == up /\ cell.inc = d.inc /\ (CheckFence => d.gen >= cell.fence)

Lineages == {"cur", "old"}

Deploy(L) ==
    LET d == D(L) IN
    /\ Acts(L) /\ ~d.deleting /\ d.rev < MaxRev
    /\ SetD(L, [d EXCEPT !.rev = @ + 1])
    /\ sent' = sent \cup {Cmd("apply", d, Key(d.epoch, d.rev + 1), None)}
    /\ UNCHANGED <<backup, restores, cell, up, jobs, goneEver, doneEver, restored>>

Delete(L) ==
    LET d == D(L) IN
    /\ Acts(L) /\ ~d.deleting /\ d.rev < RevLimit
    /\ SetD(L, [d EXCEPT !.rev = @ + 1, !.deleting = TRUE])
    /\ sent' = sent \cup {Cmd("delete", d, Key(d.epoch, d.rev + 1), None)}
    /\ UNCHANGED <<backup, restores, cell, up, jobs, goneEver, doneEver, restored>>

\* The deletion is confirmed from the cell's records: the resource is gone
\* and the tomb covers the deletion key.
ConfirmDeleted(L) ==
    LET d == D(L) IN
    /\ Acts(L) /\ d.deleting /\ ~d.gone /\ Reaches(d)
    /\ cell.cr = NoKey /\ ~Newer(DbKey(d), cell.tomb)
    /\ SetD(L, [d EXCEPT !.gone = TRUE])
    /\ goneEver' = TRUE
    /\ UNCHANGED <<backup, restores, sent, cell, up, jobs, doneEver, restored>>

StartRun(L, r) ==
    LET d == D(L) IN
    /\ Acts(L) /\ ~d.deleting /\ d.runs[r] = "none"
    /\ SetD(L, [d EXCEPT !.runs[r] = "started"])
    /\ sent' = sent \cup {Cmd("run", d, DbKey(d), r)}
    /\ UNCHANGED <<backup, restores, cell, up, jobs, goneEver, doneEver, restored>>

ConfirmRun(L, r) ==
    LET d == D(L) IN
    /\ Acts(L) /\ d.runs[r] = "started" /\ Reaches(d) /\ r \in cell.done
    /\ SetD(L, [d EXCEPT !.runs[r] = "done"])
    /\ doneEver' = doneEver \cup {r}
    /\ UNCHANGED <<backup, restores, sent, cell, up, jobs, goneEver, restored>>

\* The cell's cluster is lost and rebuilt. The rebuilt cell enrolls a new
\* identity, authorized by the current database, which revokes the old one,
\* gives the environment a new epoch and sends what the environment needs
\* there. Runs that were started on the lost instance end as lost.
Rebuild ==
    /\ Acts("cur") /\ cell.inc < MaxRebuilds + 1 /\ db.rev < RevLimit
    /\ LET inc == cell.inc + 1
           k == Key(db.epoch + 1, db.rev + 1)
           d == [db EXCEPT !.inc = inc, !.epoch = k.epoch, !.rev = k.rev,
                           !.runs = [r \in Runs |->
                                       IF CheckRunLost /\ @[r] = "started" THEN "lost" ELSE @[r]]]
           needs == IF ~db.deleting THEN {Cmd("apply", d, k, None)}
                    ELSE IF ~db.gone THEN {Cmd("delete", d, k, None)}
                    ELSE {}
           reruns == IF CheckRunLost THEN {}
                     ELSE {Cmd("run", d, k, r) : r \in {x \in Runs : db.runs[x] = "started"}}
       IN /\ db' = d
          /\ cell' = NewCell(inc, db.gen)
          /\ sent' = sent \cup needs \cup reruns
    /\ up' = TRUE
    /\ UNCHANGED <<old, oldAlive, backup, restores, jobs, goneEver, doneEver, restored>>

-----------------------------------------------------------------------------
(* Restore. *)

TakeBackup ==
    /\ db.mode = "Serving" /\ backup # db
    /\ backup' = db
    /\ UNCHANGED <<db, old, oldAlive, restores, sent, cell, up, jobs, goneEver, doneEver, restored>>

\* With a gap the database is the backup; without one, the replay reaches the
\* newest commit. The old primary stays alive or not.
Restore ==
    /\ restores < MaxRestores /\ db.mode = "Serving"
    /\ \E gap \in BOOLEAN, alive \in BOOLEAN :
         LET base == IF gap THEN backup ELSE db
         IN /\ db' = [base EXCEPT !.gen = db.gen + 1, !.mode = "Recovering"]
            /\ old' = db
            /\ oldAlive' = alive
            /\ restored' = db'
    /\ restores' = restores + 1
    /\ UNCHANGED <<backup, sent, cell, up, jobs, goneEver, doneEver>>

\* The reconciler fences the cell first: from then on the cell refuses every
\* command of an older generation, so what it holds can no longer change
\* behind the read that follows.
Fence ==
    /\ db.mode = "Recovering" /\ Reaches(db) /\ cell.fence < db.gen
    /\ CheckFence
    /\ cell' = [cell EXCEPT !.fence = db.gen]
    /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, up, jobs, goneEver, doneEver, restored>>

\* Then it reads the fenced cell's records and takes the newest of the
\* database and the cell: counters, the tomb as a confirmed deletion, runs
\* started and finished. Only then does the environment serve again.
Absorb(d, c) ==
    LET k == MaxKey(DbKey(d), c.seen)
        deleted == c.tomb # NoKey /\ c.cr = NoKey
    IN [d EXCEPT !.epoch = k.epoch, !.rev = k.rev,
                 !.deleting = @ \/ deleted, !.gone = @ \/ deleted,
                 !.runs = [r \in Runs |->
                             IF r \in c.done THEN "done"
                             ELSE IF r \in c.started /\ @[r] = "none" THEN "started"
                             ELSE @[r]],
                 !.mode = "Serving"]

Recover ==
    /\ db.mode = "Recovering"
    /\ IF CheckEvidence
       THEN /\ Reaches(db) /\ (CheckFence => cell.fence = db.gen)
            /\ db' = Absorb(db, cell)
       ELSE db' = [db EXCEPT !.mode = "Serving"]
    /\ UNCHANGED <<old, oldAlive, backup, restores, sent, cell, up, jobs, goneEver, doneEver, restored>>

\* The reachable cell has an identity the recovered database does not know:
\* a rebuild after the backup was lost with the history, and with it the
\* records that were the evidence. Nothing is sent until someone decides.
RequireRecovery ==
    /\ db.mode = "Recovering" /\ up /\ cell.inc # db.inc
    /\ db' = [db EXCEPT !.mode = "RecoveryRequired"]
    /\ UNCHANGED <<old, oldAlive, backup, restores, sent, cell, up, jobs, goneEver, doneEver, restored>>

-----------------------------------------------------------------------------
(* The cell. *)

Admit(cmd) ==
    /\ CheckIdentity => cmd.inc = cell.inc
    /\ CheckFence => cmd.gen >= cell.fence

\* An agent writes any command ever sent.
Write ==
    \E cmd \in sent :
      LET k == Key(cmd.epoch, cmd.rev)
          c == [cell EXCEPT !.fence = IF cmd.gen > @ THEN cmd.gen ELSE @]
      IN
      /\ up /\ Admit(cmd)
      /\ CASE cmd.kind = "apply" ->
                /\ Newer(k, cell.seen) /\ Newer(k, cell.tomb)
                /\ cell' = [c EXCEPT !.cr = k, !.seen = k]
                /\ UNCHANGED jobs
           [] cmd.kind = "delete" ->
                /\ Newer(k, cell.seen)
                /\ cell' = [c EXCEPT !.cr = NoKey, !.seen = k, !.tomb = k]
                /\ UNCHANGED jobs
           [] cmd.kind = "run" ->
                \* The Job is named by the run's identity: one per cell instance.
                /\ cmd.run \notin cell.started /\ cell.cr # NoKey
                /\ cell' = [c EXCEPT !.started = @ \cup {cmd.run}]
                /\ jobs' = [jobs EXCEPT ![cmd.run] = @ + 1]
      /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, up, goneEver, doneEver, restored>>

\* A run ends while its environment exists; a deletion removes its Job.
FinishRun ==
    \E r \in cell.started \ cell.done :
      /\ up /\ cell.cr # NoKey
      /\ cell' = [cell EXCEPT !.done = @ \cup {r}]
      /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, up, jobs, goneEver, doneEver, restored>>

Disconnect ==
    /\ up /\ up' = FALSE
    /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, cell, jobs, goneEver, doneEver, restored>>

Reconnect ==
    /\ ~up /\ up' = TRUE
    /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, cell, jobs, goneEver, doneEver, restored>>

-----------------------------------------------------------------------------
Next ==
    \/ \E L \in Lineages :
         \/ Deploy(L) \/ Delete(L) \/ ConfirmDeleted(L)
         \/ \E r \in Runs : StartRun(L, r) \/ ConfirmRun(L, r)
    \/ Rebuild \/ TakeBackup \/ Restore \/ Fence \/ Recover \/ RequireRecovery
    \/ Write \/ FinishRun \/ Disconnect \/ Reconnect

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety properties. *)

\* Nothing of the environment exists in a cell after a deletion was confirmed
\* (NoResurrection of section 4.6).
NoResurrection == goneEver => cell.cr = NoKey

\* A run's Job is created at most once, in any cell instance, whatever the
\* restores and rebuilds.
RunOnce == \A r \in Runs : jobs[r] <= 1

\* Once the current timeline serves, its database holds every terminal any
\* timeline confirmed: the deletion and the finished runs.
TerminalsPreserved ==
    db.mode = "Serving" =>
        /\ goneEver => db.gone
        /\ \A r \in doneEver : db.runs[r] = "done"

\* Once the current timeline serves, it knows everything the cell instance it
\* authorizes holds: no newer key, no deletion, no run it does not have.
RecoveredKnowsCell ==
    (db.mode = "Serving" /\ cell.inc = db.inc) =>
        /\ ~Newer(cell.seen, DbKey(db))
        /\ (cell.tomb # NoKey /\ cell.cr = NoKey) => db.deleting
        /\ \A r \in cell.started : db.runs[r] # "none"
        /\ \A r \in cell.done : db.runs[r] \in {"started", "done"}

\* A rebuilt cell's keys are above every key the replaced instance held: the
\* identity is new and so is the epoch.
RebuiltKeysNewer ==
    \A a, b \in sent : (a.inc < b.inc) => a.epoch < b.epoch

-----------------------------------------------------------------------------
(* Witnesses: each must be violated, which shows the safe model reaches the  *)
(* case within the bounds.                                                   *)

\* A backup from before the deletion and the run's end, restored with a gap in
\* the history and the old primary stopped. Both terminals were confirmed
\* before the restore; the reconciler recovers them from the cell and the
\* environment serves again (TestRestoreBeforeDeletionAndRunCompletion).
RestoreBeforeDeletionAndRunUnreached ==
    ~(/\ restores > 0 /\ ~restored.gone /\ \A r \in Runs : restored.runs[r] # "done"
      /\ goneEver /\ doneEver = Runs /\ ~oldAlive
      /\ db.mode = "Serving" /\ db.gone /\ \A r \in Runs : db.runs[r] = "done")

\* The evidence was lost with a rebuild the history does not know.
RecoveryRequiredUnreached == db.mode # "RecoveryRequired"

\* A cell rebuilt after the deletion, with the environment still gone.
RebuildAfterDeletionUnreached == ~(goneEver /\ cell.inc > 1 /\ db.mode = "Serving")

TypeOK ==
    /\ db.mode \in {"Serving", "Recovering", "RecoveryRequired"}
    /\ db.rev \in 1..RevLimit /\ db.epoch \in 1..(MaxRebuilds + 1)
    /\ db.runs \in [Runs -> RunStates]
    /\ old.runs \in [Runs -> RunStates] /\ oldAlive \in BOOLEAN
    /\ cell.started \subseteq Runs /\ cell.done \subseteq cell.started
    /\ jobs \in [Runs -> Nat]
    /\ restores \in 0..MaxRestores
=============================================================================
