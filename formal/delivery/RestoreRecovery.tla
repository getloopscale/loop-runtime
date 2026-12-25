--------------------------- MODULE RestoreRecovery ---------------------------
(***************************************************************************)
(* Postgres restore, old API processes and cell rebuild (phase 8 of #1062, *)
(* plan sections 4.6 and 7, R7 and M4).                                    *)
(*                                                                         *)
(* One environment, the runs in Runs, and one cell location. The API      *)
(* records its decisions in Postgres and sends commands to the cell; the  *)
(* cell keeps durable records of what it admitted (the newest key, the    *)
(* deletion tomb, the runs it started and finished). DeliveryProtocol.tla *)
(* checks the delivery itself; this model keeps what a restore or a       *)
(* rebuild can undo.                                                      *)
(*                                                                         *)
(* A restore starts from a backup and replays the archived history. The   *)
(* replay reaches the last confirmed commit, or ends before it (a gap).   *)
(* The restored database starts a new restore generation in Recovering:   *)
(* it decides nothing and sends nothing. The old primary may stay alive   *)
(* with its API processes (lineage "old"): it keeps deciding and sending  *)
(* until the cell refuses its generation. Every command it ever sent      *)
(* stays deliverable, which is also what an old process holding a claim   *)
(* in memory can do.                                                      *)
(*                                                                         *)
(* The restore fences the cell from its first step: the cell refuses     *)
(* every command and report of an older generation, so the old timeline  *)
(* can decide in its own database but reaches no cell. Recovery then      *)
(* compares. A gap, or a cell identity the restored database does not     *)
(* know, ends in RecoveryRequired: an operation was confirmed that the    *)
(* database lost, and nobody can tell which from the evidence left. So   *)
(* does a cell that holds a decision the database does not know, a       *)
(* defense for H1 that the model cannot show necessary while H1 holds.    *)
(* Otherwise the environment serves again, and the outbox sends what it   *)
(* needs at the new generation.                                           *)
(*                                                                         *)
(* A rebuild wipes the cell's cluster: every record of the cell is lost.  *)
(* The rebuilt cell enrolls a new identity, the database revokes the old  *)
(* one, and the environment gets a new placement epoch there.             *)
(*                                                                         *)
(* Environment hypotheses (each is a requirement on the implementation):  *)
(* - H1: the restore knows whether the cell may hold a decision the      *)
(*   restored database lost. After the fence it reads the cell's records  *)
(*   and judges each environment alone (RestorePerEnvironment.tla): the   *)
(*   cell ahead of the restored database, or a cell it cannot read, is    *)
(*   this model's gap.                                                    *)
(* - H2: a cell agent learns the newest restore generation, through the   *)
(*   installation's trust anchor, before it takes any command or sends    *)
(*   any report, whatever identity the restored database knows. An        *)
(*   unreachable cell takes nothing, so the fence holds from the restore. *)
(* - H3: a rebuild enrolls a new identity only once the replaced instance *)
(*   is proven destroyed (its cluster deleted, not only unreachable), so  *)
(*   what the replaced identity held is gone with it. Without that proof  *)
(*   the cell is lost for good and its retirement stays pending, as in    *)
(*   DeliveryProtocol.LoseCell.                                           *)
(*                                                                         *)
(* Failure model: every command ever sent stays deliverable, more than    *)
(* once, in any order; the cell can be unreachable at any time and come   *)
(* back (or never, with ReconnectAllowed = FALSE); any actor can stop     *)
(* between two steps; a run finishes in the cell whether or not it is     *)
(* reachable; a deletion marks the open runs cancelling, and the cell's  *)
(* confirmation resolves each to done or cancelled. Bounds:               *)
(* MaxRestores, MaxRebuilds, MaxRev.                                      *)
(*                                                                         *)
(* Not modeled, and where it is: the operator's child objects and the     *)
(* finalizer's steps (DeliveryProtocol, ApplyDesign); a second cell and    *)
(* moves (DeliveryProtocol.Move; with the history complete the database   *)
(* tracks every cell, and recovery repeats this comparison per cell); a   *)
(* replaced instance that survives the rebuild (excluded by H3); the      *)
(* steps inside a run (section 6.9, phase 6.1). RecoveryEnds says the     *)
(* recovery ends; that the recovered intent then converges is the outbox  *)
(* liveness of DeliveryProtocol, not checked here.                        *)
(*                                                                         *)
(* Each Check* constant switches one guard. The safe models set all of    *)
(* them; each mutant clears one and must produce a counterexample.        *)
(* Run every model with formal/delivery/check.sh.                          *)
(***************************************************************************)
EXTENDS Integers, FiniteSets

CONSTANTS
    Runs,             \* run identities (runUUID of section 6.9)
    MaxRev,           \* bound on the revision counter
    MaxRestores,      \* bound on restores
    MaxRebuilds,      \* bound on cell rebuilds
    ReconnectAllowed, \* an unreachable cell may come back
    CheckFence,       \* the cell refuses commands and reports of an older generation
    CheckGap,         \* a restore whose replay has a gap ends in RecoveryRequired
    CheckCancelConfirmed, \* a run is cancelled only once the cell confirms the deletion
    CheckMode,        \* the restored API decides and sends nothing while it recovers
    CheckIdentity,    \* the cell admits only commands addressed to its identity
    CheckRunLost      \* a rebuild ends the runs it lost as lost, never starts them again

None == "none"

Key(e, r) == [epoch |-> e, rev |-> r]
NoKey == Key(0, 0)
Newer(a, b) == a.epoch > b.epoch \/ (a.epoch = b.epoch /\ a.rev > b.rev)

\* A run in the database: not started, started, cancelling (the deletion was
\* decided and the cell has not confirmed it), finished, cancelled (the cell
\* confirmed the deletion and the run had not finished), or lost with the cell
\* instance that ran it (terminal: its outcome is unknown and it is never
\* started again).
RunStates == {"none", "started", "cancelling", "done", "cancelled", "lost"}
Open == {"started", "cancelling"}
Modes == {"Serving", "Recovering", "RecoveryRequired"}

VARIABLES
    db,           \* Postgres of the current timeline
    old,          \* Postgres of the old primary, with its API processes
    oldAlive,     \* the old primary still runs after the restore
    backup,       \* the newest backup of the current timeline
    restores,     \* restores so far
    sent,         \* every command ever sent, by any timeline
    cell,         \* the cell's durable records, lost by a rebuild
    up,           \* the cell is reachable
    jobs,         \* ghost: Jobs created for each run, across every cell instance
    goneEver,     \* ghost: some timeline confirmed the deletion
    doneEver,     \* ghost: runs some timeline confirmed finished
    atRestore,    \* ghost: what the last restore started from
    staleRefused, \* ghost: the cell refused a command of an older generation
    rebuiltGone   \* ghost: a rebuild happened after the deletion was confirmed

vars == <<db, old, oldAlive, backup, restores, sent, cell, up, jobs, goneEver, doneEver,
          atRestore, staleRefused, rebuiltGone>>

\* gen: restore generation; dgen: generation that decided the newest revision;
\* inc: the cell identity the database authorizes; gap: the restore's replay
\* ended before the last confirmed commit.
InitDb == [gen |-> 1, dgen |-> 1, epoch |-> 1, rev |-> 1, inc |-> 1, deleting |-> FALSE,
           gone |-> FALSE, runs |-> [r \in Runs |-> "none"], mode |-> "Serving", gap |-> FALSE]

\* inc: identity of this cell instance; fence: newest restore generation it
\* knows; cr: key of the EnvironmentRelease, NoKey when absent; seen: newest key
\* admitted, and the decision it carried (kind and deciding generation, the
\* digest of the real system); tomb: newest deletion key.
NewCell(inc, fence) ==
    [inc |-> inc, fence |-> fence, cr |-> NoKey, seen |-> NoKey, seenKind |-> None,
     seenDgen |-> 0, tomb |-> NoKey, started |-> {}, done |-> {}]

\* gen is the generation that sends the command, dgen the one that decided the
\* revision it carries. A run command carries no revision.
Cmd(kind, d, run) ==
    [kind |-> kind, epoch |-> d.epoch, rev |-> d.rev, run |-> run, inc |-> d.inc,
     gen |-> d.gen, dgen |-> d.dgen]

DbKey(d) == Key(d.epoch, d.rev)

Init ==
    /\ db = InitDb
    /\ old = InitDb
    /\ oldAlive = FALSE
    /\ backup = InitDb
    /\ restores = 0
    /\ sent = {Cmd("apply", InitDb, None)}
    /\ cell = NewCell(1, 1)
    /\ up = TRUE
    /\ jobs = [r \in Runs |-> 0]
    /\ goneEver = FALSE
    /\ doneEver = {}
    /\ atRestore = [backup |-> InitDb, db |-> InitDb, gone |-> FALSE, done |-> {}, gap |-> FALSE]
    /\ staleRefused = FALSE
    /\ rebuiltGone = FALSE

ghosts == <<goneEver, doneEver, atRestore, staleRefused, rebuiltGone>>

-----------------------------------------------------------------------------
(* API actions of a timeline: L = "cur" is the current database, L = "old" *)
(* the old primary a restore left alive. Each runs in one transaction.      *)

Lineages == {"cur", "old"}
D(L) == IF L = "cur" THEN db ELSE old
SetD(L, x) == (IF L = "cur" THEN db' = x /\ UNCHANGED old ELSE old' = x /\ UNCHANGED db)
              /\ UNCHANGED oldAlive

\* The current timeline decides only while Serving; the old one does not know
\* it was replaced.
Acts(L) == IF L = "cur" THEN (CheckMode => db.mode = "Serving") ELSE oldAlive

\* The API reaches the cell only through the identity it authorizes, and a
\* fenced cell talks to no older generation, reports included.
Reaches(d) == up /\ cell.inc = d.inc /\ (CheckFence => d.gen >= cell.fence)

Deploy(L) ==
    LET d == D(L)
        n == [d EXCEPT !.rev = @ + 1, !.dgen = d.gen]
    IN /\ Acts(L) /\ ~d.deleting /\ d.rev < MaxRev
       /\ SetD(L, n)
       /\ sent' = sent \cup {Cmd("apply", n, None)}
       /\ UNCHANGED <<backup, restores, cell, up, jobs>> /\ UNCHANGED ghosts

Delete(L) ==
    LET d == D(L)
        n == [d EXCEPT !.rev = @ + 1, !.dgen = d.gen, !.deleting = TRUE,
                       !.runs = [r \in Runs |-> IF @[r] = "started"
                                                 THEN IF CheckCancelConfirmed THEN "cancelling"
                                                      ELSE "cancelled"
                                                 ELSE @[r]]]
    IN /\ Acts(L) /\ ~d.deleting /\ d.rev <= MaxRev
       /\ SetD(L, n)
       /\ sent' = sent \cup {Cmd("delete", n, None)}
       /\ UNCHANGED <<backup, restores, cell, up, jobs>> /\ UNCHANGED ghosts

\* The deletion is confirmed from the cell's records: the resource is gone and
\* the tomb covers the deletion key. Each run still cancelling resolves from
\* the same records: finished if the cell holds its end, cancelled otherwise
\* (the deletion removed its Job before it ended).
ConfirmDeleted(L) ==
    LET d == D(L)
        fin == {r \in Runs : d.runs[r] = "cancelling" /\ r \in cell.done}
    IN
    /\ Acts(L) /\ d.deleting /\ ~d.gone /\ Reaches(d)
    /\ cell.cr = NoKey /\ ~Newer(DbKey(d), cell.tomb)
    /\ SetD(L, [d EXCEPT !.gone = TRUE,
                         !.runs = [r \in Runs |-> IF @[r] # "cancelling" THEN @[r]
                                                 ELSE IF r \in fin THEN "done" ELSE "cancelled"]])
    /\ goneEver' = TRUE
    /\ doneEver' = doneEver \cup fin
    /\ UNCHANGED <<backup, restores, sent, cell, up, jobs>>
    /\ UNCHANGED <<atRestore, staleRefused, rebuiltGone>>

StartRun(L, r) ==
    LET d == D(L) IN
    /\ Acts(L) /\ ~d.deleting /\ d.runs[r] = "none"
    /\ SetD(L, [d EXCEPT !.runs[r] = "started"])
    /\ sent' = sent \cup {Cmd("run", d, r)}
    /\ UNCHANGED <<backup, restores, cell, up, jobs>> /\ UNCHANGED ghosts

ConfirmRun(L, r) ==
    LET d == D(L) IN
    /\ Acts(L) /\ d.runs[r] = "started" /\ Reaches(d) /\ r \in cell.done
    /\ SetD(L, [d EXCEPT !.runs[r] = "done"])
    /\ doneEver' = doneEver \cup {r}
    /\ UNCHANGED <<backup, restores, sent, cell, up, jobs>>
    /\ UNCHANGED <<goneEver, atRestore, staleRefused, rebuiltGone>>

\* The outbox sends again what the environment needs, at the current
\* generation: the newest revision, or the deletion, and the started runs.
Resend ==
    /\ Acts("cur") /\ Reaches(db) /\ ~db.gone
    /\ sent' = sent \cup {Cmd(IF db.deleting THEN "delete" ELSE "apply", db, None)}
                    \cup {Cmd("run", db, r) : r \in {x \in Runs : db.runs[x] = "started"}}
    /\ UNCHANGED <<db, old, oldAlive, backup, restores, cell, up, jobs>> /\ UNCHANGED ghosts

\* The cell's cluster is lost and rebuilt. The rebuilt cell enrolls a new
\* identity, authorized by the current database, which revokes the old one,
\* gives the environment a new epoch and sends what it needs there. Runs that
\* were started on the lost instance end as lost.
Rebuild ==
    /\ Acts("cur") /\ cell.inc <= MaxRebuilds
    /\ LET d == [db EXCEPT !.inc = cell.inc + 1, !.epoch = @ + 1, !.rev = @ + 1, !.dgen = db.gen,
                           !.runs = [r \in Runs |->
                                       IF CheckRunLost /\ @[r] \in Open THEN "lost" ELSE @[r]]]
           needs == IF db.gone THEN {}
                    ELSE {Cmd(IF db.deleting THEN "delete" ELSE "apply", d, None)}
           reruns == IF CheckRunLost THEN {}
                     ELSE {Cmd("run", d, r) : r \in {x \in Runs : db.runs[x] = "started"}}
       IN /\ db' = d
          /\ cell' = NewCell(cell.inc + 1, db.gen)
          /\ sent' = sent \cup needs \cup reruns
    /\ up' = TRUE
    /\ rebuiltGone' = (rebuiltGone \/ db.gone)
    /\ UNCHANGED <<old, oldAlive, backup, restores, jobs>>
    /\ UNCHANGED <<goneEver, doneEver, atRestore, staleRefused>>

-----------------------------------------------------------------------------
(* Restore. *)

TakeBackup ==
    /\ db.mode = "Serving" /\ backup # db
    /\ backup' = db
    /\ UNCHANGED <<db, old, oldAlive, restores, sent, cell, up, jobs>> /\ UNCHANGED ghosts

\* The replay reaches the last confirmed commit, or the database is the backup
\* and the restore knows of the gap (H1). The old primary stays alive or not.
Restore ==
    /\ restores < MaxRestores /\ db.mode = "Serving"
    /\ \E gap \in BOOLEAN, alive \in BOOLEAN :
         LET base == IF gap THEN backup ELSE db
         IN /\ db' = [base EXCEPT !.gen = db.gen + 1, !.mode = "Recovering", !.gap = gap]
            /\ old' = db
            /\ oldAlive' = alive
            /\ atRestore' = [backup |-> backup, db |-> db, gone |-> goneEver, done |-> doneEver,
                             gap |-> gap]
    /\ restores' = restores + 1
    \* The fence holds from the restore's first step (H2).
    /\ cell' = [cell EXCEPT !.fence = db.gen + 1]
    /\ UNCHANGED <<backup, sent, up, jobs>>
    /\ UNCHANGED <<goneEver, doneEver, staleRefused, rebuiltGone>>

\* The cell holds nothing the database does not know: no newer key, no other
\* decision under the database's key, no tomb, no run.
Known(d, c) ==
    /\ ~Newer(c.seen, DbKey(d))
    /\ c.seen = DbKey(d) =>
         (c.seenDgen = d.dgen /\ c.seenKind = IF d.deleting THEN "delete" ELSE "apply")
    /\ c.tomb # NoKey => d.deleting
    /\ \A r \in c.started : d.runs[r] # "none"
    /\ \A r \in c.done : d.runs[r] \in Open \cup {"done"}

Fenced == cell.fence = db.gen

Recover ==
    /\ db.mode = "Recovering" /\ Fenced /\ up /\ cell.inc = db.inc
    /\ CheckGap => ~db.gap
    /\ Known(db, cell)
    /\ db' = [db EXCEPT !.mode = "Serving"]
    /\ UNCHANGED <<old, oldAlive, backup, restores, sent, cell, up, jobs>> /\ UNCHANGED ghosts

\* A gap, an identity the restored database does not know (a rebuild lost with
\* the history, and with it the records that were the evidence), or a cell
\* that holds something unknown: nothing is sent until someone decides. A gap
\* is known from the history alone (H1), so it needs no answer from the cell.
RequireRecovery ==
    /\ db.mode = "Recovering"
    /\ \/ db.gap
       \/ Fenced /\ up /\ (cell.inc # db.inc \/ ~Known(db, cell))
    /\ db' = [db EXCEPT !.mode = "RecoveryRequired"]
    /\ UNCHANGED <<old, oldAlive, backup, restores, sent, cell, up, jobs>> /\ UNCHANGED ghosts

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
                /\ cell' = [c EXCEPT !.cr = k, !.seen = k, !.seenKind = "apply", !.seenDgen = cmd.dgen]
                /\ UNCHANGED jobs
           [] cmd.kind = "delete" ->
                /\ Newer(k, cell.seen)
                /\ cell' = [c EXCEPT !.cr = NoKey, !.seen = k, !.tomb = k, !.seenKind = "delete",
                                     !.seenDgen = cmd.dgen]
                /\ UNCHANGED jobs
           [] cmd.kind = "run" ->
                \* The Job is named by the run's identity: one per cell instance.
                /\ cmd.run \notin cell.started /\ cell.cr # NoKey
                /\ cell' = [c EXCEPT !.started = @ \cup {cmd.run}]
                /\ jobs' = [jobs EXCEPT ![cmd.run] = @ + 1]
      /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, up>> /\ UNCHANGED ghosts

\* The cell refuses a command of an older generation (a witness records it).
RefuseStale ==
    /\ CheckFence /\ up /\ ~staleRefused
    /\ \E cmd \in sent : cmd.inc = cell.inc /\ cmd.gen < cell.fence
    /\ staleRefused' = TRUE
    /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, cell, up, jobs>>
    /\ UNCHANGED <<goneEver, doneEver, atRestore, rebuiltGone>>

\* A run ends while its environment exists, reachable or not; a deletion
\* removes its Job.
FinishRun ==
    \E r \in cell.started \ cell.done :
      /\ cell.cr # NoKey
      /\ cell' = [cell EXCEPT !.done = @ \cup {r}]
      /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, up, jobs>> /\ UNCHANGED ghosts

Disconnect ==
    /\ up /\ up' = FALSE
    /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, cell, jobs>> /\ UNCHANGED ghosts

Reconnect ==
    /\ ReconnectAllowed /\ ~up /\ up' = TRUE
    /\ UNCHANGED <<db, old, oldAlive, backup, restores, sent, cell, jobs>> /\ UNCHANGED ghosts

-----------------------------------------------------------------------------
Next ==
    \/ \E L \in Lineages :
         \/ Deploy(L) \/ Delete(L) \/ ConfirmDeleted(L)
         \/ \E r \in Runs : StartRun(L, r) \/ ConfirmRun(L, r)
    \/ Resend \/ Rebuild \/ TakeBackup \/ Restore \/ Recover \/ RequireRecovery
    \/ Write \/ RefuseStale \/ FinishRun \/ Disconnect \/ Reconnect

Spec == Init /\ [][Next]_vars

\* Progress: an unreachable cell that may come back does (ReconnectAllowed),
\* and the recovery steps are taken whenever the cell is reachable infinitely
\* often.
LiveSpec == Spec /\ WF_vars(Reconnect) /\ SF_vars(Recover) /\ SF_vars(RequireRecovery)

-----------------------------------------------------------------------------
(* Safety properties. *)

\* Nothing of the environment exists in a cell after a deletion was confirmed
\* (NoResurrection of section 4.6).
NoResurrection == goneEver => cell.cr = NoKey

\* A run's Job is created at most once, in any cell instance, whatever the
\* restores and rebuilds.
RunOnce == \A r \in Runs : jobs[r] <= 1

\* A run recorded as cancelled did not finish on the cell instance the database
\* authorizes, and nothing of it runs there (section 6.9: Cancelled only after
\* the Job is gone).
CancelledNeverFinished ==
    \A r \in Runs : (db.runs[r] = "cancelled" /\ cell.inc = db.inc) =>
        /\ r \notin cell.done
        /\ (r \in cell.started => cell.cr = NoKey)

\* Once the current timeline serves after a restore, it holds every decision
\* confirmed before the restore (R7): its newest revision is at least the one
\* the replaced database had, and the same decision when the key is the same.
ConfirmedIntentsPreserved ==
    (db.mode = "Serving" /\ restores > 0) =>
        /\ ~Newer(DbKey(atRestore.db), DbKey(db))
        /\ DbKey(atRestore.db) = DbKey(db) =>
             (atRestore.db.dgen = db.dgen /\ atRestore.db.deleting = db.deleting)

\* Once the current timeline serves, it holds every terminal confirmed before
\* the last restore: the deletion and the finished runs.
TerminalsPreserved ==
    db.mode = "Serving" =>
        /\ atRestore.gone => db.gone
        /\ \A r \in atRestore.done : db.runs[r] = "done"

\* Once the current timeline serves, it knows everything the cell instance it
\* authorizes holds.
RecoveredKnowsCell == (db.mode = "Serving" /\ cell.inc = db.inc) => Known(db, cell)

\* While the current timeline does not serve, a fenced cell admits nothing:
\* no key, no tomb, no Job (a Job already running may still finish).
FencedCellFrozen ==
    [][(db.mode # "Serving" /\ db.mode' # "Serving" /\ cell.fence = db.gen /\ cell'.inc = cell.inc) =>
         (cell'.seen = cell.seen /\ cell'.tomb = cell.tomb /\ cell'.cr = cell.cr
          /\ cell'.started = cell.started)]_vars

\* A rebuilt cell's keys are above every key the replaced instance held.
RebuiltKeysNewer ==
    \A a, b \in sent : (a.kind # "run" /\ b.kind # "run" /\ a.inc < b.inc) => a.epoch < b.epoch

\* Progress: a recovery ends, in Serving or in RecoveryRequired, when the cell
\* comes back.
RecoveryEnds == [](db.mode = "Recovering" => <>(db.mode # "Recovering"))

TypeOK ==
    /\ db.mode \in Modes /\ db.gap \in BOOLEAN
    /\ db.rev \in 1..(MaxRev + 1 + MaxRebuilds) /\ db.epoch \in 1..(MaxRebuilds + 1)
    /\ db.gen \in 1..(MaxRestores + 1) /\ db.dgen \in 1..db.gen
    /\ db.inc \in 1..(MaxRebuilds + 1)
    /\ db.runs \in [Runs -> RunStates] /\ old.runs \in [Runs -> RunStates]
    /\ backup.mode = "Serving" /\ oldAlive \in BOOLEAN
    /\ cell.inc \in 1..(MaxRebuilds + 1) /\ cell.fence \in 1..(MaxRestores + 1)
    /\ cell.started \subseteq Runs /\ cell.done \subseteq cell.started
    /\ ~Newer(cell.cr, cell.seen) /\ ~Newer(cell.tomb, cell.seen)
    /\ \A m \in sent : m.kind \in {"apply", "delete", "run"} /\ m.dgen <= m.gen
    /\ jobs \in [Runs -> Nat] /\ restores \in 0..MaxRestores

-----------------------------------------------------------------------------
(* Witnesses: each must be violated, which shows the safe model reaches the  *)
(* case within the bounds.                                                   *)

\* TestRestoreBeforeDeletionAndRunCompletion: a backup from before the
\* deletion and the run's end, both confirmed before the restore; the replay
\* reaches the last commit; the old primary stays alive and the fenced cell
\* refuses a command of the old generation; the environment serves again with
\* both terminals.
RestoreBeforeDeletionAndRunUnreached ==
    ~(/\ restores > 0 /\ ~atRestore.gap /\ oldAlive /\ staleRefused
      /\ ~atRestore.backup.deleting /\ \A r \in Runs : atRestore.backup.runs[r] = "none"
      /\ atRestore.gone /\ atRestore.done = Runs
      /\ db.mode = "Serving" /\ db.gone /\ \A r \in Runs : db.runs[r] = "done")

\* The same restore with a gap: the environment waits in RecoveryRequired.
RecoveryRequiredAfterGapUnreached ==
    ~(/\ restores > 0 /\ atRestore.gap /\ oldAlive
      /\ ~atRestore.backup.deleting /\ \A r \in Runs : atRestore.backup.runs[r] = "none"
      /\ atRestore.gone /\ atRestore.done = Runs
      /\ db.mode = "RecoveryRequired")

\* A rebuild after the deletion was confirmed, the environment still gone.
RebuildAfterDeletionUnreached == ~(rebuiltGone /\ db.mode = "Serving" /\ cell.inc > 1)
=============================================================================
