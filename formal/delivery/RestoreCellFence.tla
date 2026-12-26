--------------------------- MODULE RestoreCellFence ---------------------------
(***************************************************************************)
(* The fence a restore puts on a cell, one object at a time (#1309).        *)
(* RestorePerEnvironment.tla takes the fence as one atomic step; this model *)
(* shows how the cell's API server makes it one.                            *)
(*                                                                         *)
(* Each environment has two objects in the cell: its EnvironmentRegistration *)
(* (the placement epoch, and the tombstone once the environment is deleted) *)
(* and its EnvironmentRelease. A release's rev stands for its key, (epoch,  *)
(* revision) in lexicographic order; the registration's epoch is apart,     *)
(* because a registration can authorize a placement the restored database  *)
(* does not know while the cell holds no release for it yet. No one but the *)
(* namespace controller deletes either object (the cell's admission policy *)
(* loop-runtime-delivery-records-deletion): a deletion is the registration's *)
(* tombstone, which stays, after which the barrier removes the namespace    *)
(* with everything in it (Cleanup, to Gone). The mutant RegistrationDeletable *)
(* lets the registry writer delete a registration and create it again.      *)
(*                                                                         *)
(* Before the loss, the cell took commands of restore generation 1 and may  *)
(* still hold some in memory: an apply of the release (CREATE when there is *)
(* none, UPDATE otherwise), a tombstone or a new epoch of the registration. *)
(* Any of them can land at any later moment. A CREATE is admitted and then  *)
(* stored, and the storage only checks that no object has the key: one     *)
(* admitted before Cleanup can be stored after it (Kubernetes 1.34,         *)
(* registry/store.go Create), as an orphan under the name of a namespace   *)
(* that is gone. The model assumes the operator never serves an orphan,    *)
(* and no property checks it: the orphan has no namespace, or a namespace  *)
(* created again for cleanup where every operator write is refused. A      *)
(* report of a tombstoned environment carries the tombstone and no         *)
(* release.                                                                *)
(*                                                                         *)
(* An UPDATE of generation 1 comes from an agent that writes the field, or  *)
(* from one built before it. The second sends its server-side apply under   *)
(* the same field manager as the fence, so the apply removes the field and  *)
(* the stored object would read as generation 1                             *)
(* (TestFencedReleaseRefusesAnOlderWrite proves both halves). Either way    *)
(* the write is of generation 1. For a registration this is a hypothesis:  *)
(* no production code writes registrations yet, and the agent may only get *)
(* and list them. The change that adds the registration writer must show   *)
(* that a held write carries its own generation 1 (a merge patch, or a     *)
(* writer that reads the object and applies an old command to it, keeps    *)
(* generation 2, and the policy admits it) and that whoever sends the      *)
(* fence may write registrations. The operator may send an UPDATE carrying *)
(* a release it read earlier, conditioned on that resourceVersion; the     *)
(* release policy also refuses any change of the spec by the operator, so  *)
(* the condition is redundant there (the mutant WithoutVersion passes and  *)
(* WithoutVersionAndSpecRule fails). A metadata-only change keeps ver      *)
(* here; Kubernetes bumps the resourceVersion for it, which only adds      *)
(* conflicts. A write to the status subresource keeps the stored spec and  *)
(* is left out.                                                            *)
(*                                                                         *)
(* After the point-in-time restore no environment the restored database     *)
(* holds is Serving (delivery_begin_restore), so the restored API sends     *)
(* them no command before its judgment. The set of environments is fixed:   *)
(* one registered after the restore began has a new UID and no history to   *)
(* roll back, and is not judged here. The restored API asks the cell to     *)
(* fence with generation 2. A session of the agent acknowledges, then sets  *)
(* restoreGeneration to 2 on each registration and release by conditional  *)
(* UPDATE, or creates a release that holds only the fence where there is    *)
(* none. The agent process can die at any point; the next one opens a new  *)
(* session and fences again. Any session can send a report at any moment,  *)
(* of what it reads from the API server then, for every environment at      *)
(* once: the key, the epoch, the tombstone and the generation it read on    *)
(* both objects.                                                            *)
(*                                                                         *)
(* The restored API takes a report only from the session that acknowledged *)
(* the newest fence request, and only when every generation in it is 2: a  *)
(* report read before an object was fenced says so itself, except for the  *)
(* release of a tombstoned environment, which the report leaves out. That  *)
(* release may still take a held write of generation 1 after a complete    *)
(* verdict, which CompleteCellNotAhead allows for a deletion the restored  *)
(* database holds. The API discards any other report. It judges once it    *)
(* took a report, or once the operator declares the cell unreadable        *)
(* (GiveUp). With no report taken every environment is RecoveryRequired; a *)
(* report taken before the judgment counts even after GiveUp. After a      *)
(* complete verdict it sends the restored intent                         *)
(* again (Resend), or the next revision (NewCommand), or the deletion the   *)
(* restored database holds (NewTombstone), all at generation 2.             *)
(*                                                                         *)
(* The admission policy compares every UPDATE with the stored object it      *)
(* replaces (oldObject), which the API server reads inside the same         *)
(* conditional write to etcd: restoreGeneration never goes down.            *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, TLC

CONSTANTS Envs, MaxRev, MaxEpoch, MaxPending, MaxSessions,
          MaxReports,         \* reports in flight at once
          InitiallyAbsent,    \* restrict Init to a release absent and a command held per environment
          Mutant              \* "none", or the one guard taken away (see Mutants)

Mutants == {"none", "no-release-admission", "no-registration-admission", "strict-admission",
            "admission-from-cache", "serve-fence-only", "no-session", "no-generations",
            "no-fence-only-create", "absent-as-fenced", "no-version", "no-version-no-spec-rule",
            "strict-agree", "no-epoch", "registration-deletable"}
ASSUME Mutant \in Mutants

Old == 1
New == 2

NoRel == [st |-> "absent", rev |-> 0, gen |-> 0, ver |-> 0]
Gone  == [st |-> "gone", rev |-> 0, gen |-> 0, ver |-> 0]
Live(r, g, v) == [st |-> "live", rev |-> r, gen |-> g, ver |-> v]
Orphan(r) == [st |-> "orphan", rev |-> r, gen |-> Old, ver |-> 1]
FenceOnly(v) == [st |-> "fence", rev |-> 0, gen |-> New, ver |-> v]
Stored(r) == r.st \in {"live", "fence"}

Ops(e) == {[env |-> e, kind |-> "apply", rev |-> r] : r \in 1..MaxRev}
          \cup {[env |-> e, kind |-> "tombstone", rev |-> 0]}
          \cup {[env |-> e, kind |-> "epoch", rev |-> p] : p \in 2..MaxEpoch}

VARIABLES lostRev, lostDel, lostEp, restRev, restDel, restEp, \* the lost and the restored database
          rel, reg, pending, admitted, metaRead, metaDone,     \* the cell
          session, sessions, ackSession, fencing, partialAtCrash, \* the agent's sessions
          fenceCache, inbox, accepted, acceptedSession, evidence, gaveUp,
          judged, verdict, sent, served,
          refused, oldAfterFence

vars == <<lostRev, lostDel, lostEp, restRev, restDel, restEp, rel, reg, pending, admitted, metaRead,
          metaDone, session, sessions, ackSession, fencing, partialAtCrash, fenceCache, inbox,
          accepted, acceptedSession, evidence, gaveUp, judged, verdict, sent, served, refused,
          oldAfterFence>>

db == <<lostRev, lostDel, lostEp, restRev, restDel, restEp>>
agentVars == <<session, sessions, ackSession, fencing, partialAtCrash>>
apiVars == <<fenceCache, inbox, accepted, acceptedSession, evidence, gaveUp, judged, verdict, sent>>

Init ==
    /\ lostRev \in [Envs -> 0..MaxRev] /\ lostDel \in [Envs -> BOOLEAN]
    /\ lostEp \in [Envs -> 1..MaxEpoch]
    /\ restRev \in {f \in [Envs -> 0..MaxRev] : \A e \in Envs : f[e] <= lostRev[e]}
    /\ restDel \in {f \in [Envs -> BOOLEAN] : \A e \in Envs : f[e] => lostDel[e]}
    /\ restEp \in {f \in [Envs -> 1..MaxEpoch] : \A e \in Envs : f[e] <= lostEp[e]}
    /\ reg \in {f \in [Envs -> [tomb : BOOLEAN, gen : {Old}, ep : 1..MaxEpoch]] :
                   \A e \in Envs : (f[e].tomb => lostDel[e]) /\ f[e].ep <= lostEp[e]}
    /\ rel \in {f \in [Envs -> {NoRel, Gone} \cup {Live(r, Old, 1) : r \in 1..MaxRev}] :
                   \A e \in Envs : /\ f[e].rev <= lostRev[e]
                                  /\ f[e] = Gone => reg[e].tomb}
    /\ pending \in {p \in SUBSET UNION {Ops(e) : e \in Envs} :
                     /\ Cardinality(p) <= MaxPending
                     /\ \A o \in p : /\ o.kind = "apply" => o.rev <= lostRev[o.env]
                                     /\ o.kind = "tombstone" => lostDel[o.env]
                                     /\ o.kind = "epoch" => o.rev <= lostEp[o.env]}
    /\ InitiallyAbsent =>
          /\ \A e \in Envs : /\ rel[e] = NoRel /\ ~reg[e].tomb /\ ~restDel[e] /\ ~lostDel[e]
                             /\ restRev[e] = 0 /\ lostRev[e] = 1
          /\ Cardinality(pending) = Cardinality(Envs)
    /\ admitted = {} /\ metaRead = [e \in Envs |-> NoRel] /\ metaDone = {}
    /\ session = 1 /\ sessions = 1 /\ ackSession = 0 /\ fencing = FALSE /\ partialAtCrash = FALSE
    /\ fenceCache = Old
    /\ inbox = {} /\ accepted = FALSE /\ acceptedSession = 0 /\ gaveUp = FALSE
    /\ evidence = [e \in Envs |-> [rev |-> 0, tomb |-> FALSE, ep |-> 1]]
    /\ judged = FALSE /\ verdict = [e \in Envs |-> "none"] /\ sent = [e \in Envs |-> 0]
    /\ served = [e \in Envs |-> 0]
    /\ refused = FALSE /\ oldAfterFence = FALSE

\* Whether the policy admits an UPDATE of generation g over a stored object of generation s.
Admits(s, g, object) ==
    CASE Mutant = "no-release-admission" /\ object = "release" -> TRUE
      [] Mutant = "no-registration-admission" /\ object = "registration" -> TRUE
      [] Mutant = "admission-from-cache" -> g >= fenceCache
      [] Mutant = "strict-admission" -> g > s
      [] OTHER -> g >= s

\* An old write that lands on an object the fence already holds.
Landed(fencedBefore) == IF fencedBefore THEN oldAfterFence' = TRUE ELSE UNCHANGED oldAfterFence

\* An old write of the registration: a tombstone or a new placement epoch.
OldRegistrationWrite(e, new) ==
    IF Admits(reg[e].gen, Old, "registration")
    THEN /\ reg' = [reg EXCEPT ![e] = new]
         /\ Landed(reg[e].gen = New)
    ELSE UNCHANGED <<reg, oldAfterFence>>

\* A command the cell took before the loss lands, or is refused. A CREATE is only admitted
\* here; StoreCreate writes it.
OldWrite(o) ==
    /\ o \in pending
    /\ pending' = pending \ {o}
    /\ LET e == o.env IN
       CASE o.kind = "apply" /\ rel[e].st = "absent" ->
                 /\ admitted' = admitted \cup {o}
                 /\ UNCHANGED <<rel, reg, oldAfterFence>>
         [] o.kind = "apply" /\ Stored(rel[e]) ->
                 /\ IF Admits(rel[e].gen, Old, "release") /\ (rel[e].st = "fence" \/ o.rev >= rel[e].rev)
                    THEN /\ rel' = [rel EXCEPT ![e] = Live(o.rev, Old, rel[e].ver + 1)]
                         /\ Landed(rel[e].gen = New)
                    ELSE UNCHANGED <<rel, oldAfterFence>>
                 /\ UNCHANGED <<reg, admitted>>
         [] o.kind = "apply" /\ rel[e].st \in {"gone", "orphan"} ->
                 UNCHANGED <<rel, reg, admitted, oldAfterFence>>
         [] o.kind = "tombstone" ->
                 /\ OldRegistrationWrite(e, [reg[e] EXCEPT !.tomb = TRUE, !.gen = Old])
                 /\ UNCHANGED <<rel, admitted>>
         [] o.kind = "epoch" ->
                 /\ IF reg[e].ep < o.rev
                    THEN OldRegistrationWrite(e, [reg[e] EXCEPT !.ep = o.rev, !.gen = Old])
                    ELSE UNCHANGED <<reg, oldAfterFence>>
                 /\ UNCHANGED <<rel, admitted>>
    /\ UNCHANGED <<db, metaRead, metaDone, agentVars, apiVars, served, refused>>

\* The storage writes an admitted CREATE if no object has the key, wherever the namespace is.
StoreCreate(o) ==
    /\ o \in admitted
    /\ admitted' = admitted \ {o}
    /\ LET e == o.env IN
       rel' = [rel EXCEPT ![e] = CASE rel[e].st = "absent" -> Live(o.rev, Old, 1)
                                   [] rel[e].st = "gone" -> Orphan(o.rev)
                                   [] OTHER -> rel[e]]
    /\ UNCHANGED <<db, reg, pending, metaRead, metaDone, agentVars, apiVars, served, refused,
                   oldAfterFence>>

\* After the tombstone, the barrier removes the namespace and the release with it.
Cleanup(e) ==
    /\ reg[e].tomb /\ rel[e].st \in {"absent", "live", "fence"}
    /\ rel' = [rel EXCEPT ![e] = Gone]
    /\ UNCHANGED <<db, reg, pending, admitted, metaRead, metaDone, agentVars, apiVars, served,
                   refused, oldAfterFence>>

\* Mutant: the registry writer deletes a registration and creates it again, at generation 1.
ReplaceRegistration(e) ==
    /\ Mutant = "registration-deletable" /\ reg[e].gen = New
    /\ reg' = [reg EXCEPT ![e].gen = Old]
    /\ UNCHANGED <<db, rel, pending, admitted, metaRead, metaDone, agentVars, apiVars, served,
                   refused, oldAfterFence>>

\* The operator reads a release and later sends an UPDATE carrying what it read.
MetaRead(e) ==
    /\ Stored(rel[e]) /\ metaRead[e] = NoRel /\ e \notin metaDone
    /\ metaRead' = [metaRead EXCEPT ![e] = rel[e]]
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaDone, agentVars, apiVars, served, refused,
                   oldAfterFence>>

SameSpec(a, b) == a.st = b.st /\ a.rev = b.rev /\ a.gen = b.gen

MetaWrite(e) ==
    /\ metaRead[e] # NoRel
    /\ metaRead' = [metaRead EXCEPT ![e] = NoRel]
    /\ metaDone' = metaDone \cup {e}
    /\ IF /\ Stored(rel[e])
          /\ (Mutant \notin {"no-version", "no-version-no-spec-rule"} => rel[e].ver = metaRead[e].ver)
          /\ (Mutant # "no-version-no-spec-rule" => SameSpec(metaRead[e], rel[e]))
          /\ Admits(rel[e].gen, metaRead[e].gen, "release")
       THEN /\ rel' = [rel EXCEPT ![e] = IF SameSpec(metaRead[e], rel[e]) THEN rel[e]
                                          ELSE [metaRead[e] EXCEPT !.ver = rel[e].ver + 1]]
            /\ Landed(rel[e].gen = New /\ metaRead[e].gen = Old)
       ELSE UNCHANGED <<rel, oldAfterFence>>
    /\ UNCHANGED <<db, reg, pending, admitted, agentVars, apiVars, served, refused>>

\* The operator serves what the release holds; never an orphan.
Serve(e) ==
    /\ \/ rel[e].st = "live"
       \/ rel[e].st = "fence" /\ Mutant = "serve-fence-only"
    /\ served' = [served EXCEPT ![e] = IF rel[e].st = "fence" THEN -1 ELSE rel[e].rev]
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, agentVars, apiVars, refused,
                   oldAfterFence>>

\* Whether every object of the cell holds the fence. A gone release was fenced by its
\* namespace; an orphan is never read.
RelGen(e) == CASE Stored(rel[e]) -> rel[e].gen
             [] rel[e].st \in {"gone", "orphan"} -> New
             [] rel[e].st = "absent" -> IF Mutant = "absent-as-fenced" THEN New ELSE Old
AllFenced == \A e \in Envs : reg[e].gen = New /\ RelGen(e) = New
SomeFenced == \E e \in Envs : reg[e].gen = New \/ (Stored(rel[e]) /\ rel[e].gen = New)

\* The agent process dies; the next one opens a new session.
Crash ==
    /\ sessions < MaxSessions
    /\ sessions' = sessions + 1 /\ session' = sessions + 1 /\ fencing' = FALSE
    /\ partialAtCrash' = (fencing /\ SomeFenced /\ ~AllFenced)
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, ackSession, apiVars, served,
                   refused, oldAfterFence>>

\* The current session acknowledges the fence request; the restored API records it.
Acknowledge ==
    /\ ~fencing /\ ~judged
    /\ fencing' = TRUE /\ ackSession' = session
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, session, sessions,
                   partialAtCrash, apiVars, served, refused, oldAfterFence>>

\* One fencing write, which may repeat one that already landed. A conflict on the
\* resourceVersion re-reads and writes again, so one step stands for the write that lands.
FenceRegistration(e) ==
    /\ fencing
    /\ IF Admits(reg[e].gen, New, "registration")
       THEN /\ reg' = [reg EXCEPT ![e].gen = New] /\ UNCHANGED refused
       ELSE /\ refused' = TRUE /\ UNCHANGED reg
    /\ UNCHANGED <<db, rel, pending, admitted, metaRead, metaDone, agentVars, apiVars, served,
                   oldAfterFence>>

FenceRelease(e) ==
    /\ fencing
    /\ CASE rel[e].st = "absent" ->
              /\ rel' = [rel EXCEPT ![e] = IF Mutant \in {"no-fence-only-create", "absent-as-fenced"}
                                           THEN NoRel ELSE FenceOnly(1)]
              /\ UNCHANGED refused
         [] Stored(rel[e]) ->
              IF Admits(rel[e].gen, New, "release")
              THEN /\ rel' = [rel EXCEPT ![e].gen = New,
                                         ![e].ver = IF rel[e].gen = New THEN rel[e].ver
                                                    ELSE rel[e].ver + 1]
                   /\ UNCHANGED refused
              ELSE /\ refused' = TRUE /\ UNCHANGED rel
         [] rel[e].st \in {"gone", "orphan"} -> UNCHANGED <<rel, refused>>
    /\ UNCHANGED <<db, reg, pending, admitted, metaRead, metaDone, agentVars, apiVars, served,
                   oldAfterFence>>

\* The mutant's cache catches up with the fence once every object holds it.
SyncCache ==
    /\ fenceCache = Old /\ AllFenced
    /\ fenceCache' = New
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, agentVars, inbox, accepted,
                   acceptedSession, evidence, gaveUp, judged, verdict, sent, served, refused,
                   oldAfterFence>>

\* Any session reports what it reads now. A tombstoned environment's entry is its tombstone.
Report ==
    /\ ~judged /\ Cardinality(inbox) < MaxReports
    /\ inbox' = inbox \cup {[sess |-> session,
                             env  |-> [e \in Envs |->
                                        [rev  |-> IF rel[e].st = "live" /\ ~reg[e].tomb THEN rel[e].rev ELSE 0,
                                         tomb |-> reg[e].tomb,
                                         ep   |-> reg[e].ep,
                                         gen  |-> IF reg[e].gen = New /\ (reg[e].tomb \/ RelGen(e) = New)
                                                  THEN New ELSE Old]]]}
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, agentVars, fenceCache, accepted,
                   acceptedSession, evidence, gaveUp, judged, verdict, sent, served, refused,
                   oldAfterFence>>

Eligible(r) == /\ ackSession # 0
               /\ Mutant # "no-session" => r.sess = ackSession
               /\ Mutant # "no-generations" => \A e \in Envs : r.env[e].gen = New

Accept(r) ==
    /\ r \in inbox /\ ~accepted /\ ~judged /\ Eligible(r)
    /\ accepted' = TRUE /\ acceptedSession' = r.sess
    /\ evidence' = [e \in Envs |-> [rev |-> r.env[e].rev, tomb |-> r.env[e].tomb, ep |-> r.env[e].ep]]
    /\ inbox' = inbox \ {r}
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, agentVars, fenceCache, gaveUp,
                   judged, verdict, sent, served, refused, oldAfterFence>>

\* The restored API throws away a report it cannot take.
Discard(r) ==
    /\ r \in inbox /\ ~Eligible(r)
    /\ inbox' = inbox \ {r}
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, agentVars, fenceCache, accepted,
                   acceptedSession, evidence, gaveUp, judged, verdict, sent, served, refused,
                   oldAfterFence>>

\* The operator of the restore declares the cell unreadable.
GiveUp ==
    /\ ~judged /\ ~accepted /\ ~gaveUp
    /\ gaveUp' = TRUE
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, agentVars, fenceCache, inbox,
                   accepted, acceptedSession, evidence, judged, verdict, sent, served, refused,
                   oldAfterFence>>

\* What the restored database can take as complete for one environment.
Agrees(ev, e) == /\ ev.tomb => restDel[e]
                 /\ IF Mutant = "strict-agree" THEN ev.rev < restRev[e] ELSE ev.rev <= restRev[e]
                 /\ Mutant # "no-epoch" => ev.ep <= restEp[e]

Judge ==
    /\ ~judged /\ (accepted \/ gaveUp)
    /\ judged' = TRUE
    /\ verdict' = [e \in Envs |-> IF accepted /\ Agrees(evidence[e], e) THEN "complete" ELSE "required"]
    /\ UNCHANGED <<db, rel, reg, pending, admitted, metaRead, metaDone, agentVars, fenceCache, inbox,
                   accepted, acceptedSession, evidence, gaveUp, sent, served, refused, oldAfterFence>>

\* A write of generation 2 after a complete verdict: the release at revision r.
SendRevision(e, r) ==
    /\ sent' = [sent EXCEPT ![e] = r]
    /\ IF Admits(rel[e].gen, New, "release") /\ (rel[e].st = "fence" \/ r >= rel[e].rev)
       THEN /\ rel' = [rel EXCEPT ![e] = Live(r, New, IF rel[e].st = "live" /\ rel[e].rev = r /\ rel[e].gen = New
                                                      THEN rel[e].ver ELSE rel[e].ver + 1)]
            /\ UNCHANGED refused
       ELSE /\ refused' = TRUE /\ UNCHANGED rel
    /\ UNCHANGED <<db, reg, pending, admitted, metaRead, metaDone, agentVars, fenceCache, inbox,
                   accepted, acceptedSession, evidence, gaveUp, judged, verdict, served, oldAfterFence>>

Live2(e) == verdict[e] = "complete" /\ ~restDel[e] /\ sent[e] = 0 /\ Stored(rel[e])

\* The restored intent again, at its own revision, and the next revision.
Resend(e) == Live2(e) /\ restRev[e] > 0 /\ SendRevision(e, restRev[e])
NewCommand(e) == Live2(e) /\ SendRevision(e, restRev[e] + 1)

\* The deletion the restored database holds and the cell does not.
NewTombstone(e) ==
    /\ verdict[e] = "complete" /\ restDel[e] /\ ~reg[e].tomb
    /\ IF Admits(reg[e].gen, New, "registration")
       THEN /\ reg' = [reg EXCEPT ![e].tomb = TRUE, ![e].gen = New] /\ UNCHANGED refused
       ELSE /\ refused' = TRUE /\ UNCHANGED reg
    /\ UNCHANGED <<db, rel, pending, admitted, metaRead, metaDone, agentVars, apiVars, served,
                   oldAfterFence>>

Next == \/ \E o \in pending : OldWrite(o)
        \/ \E o \in admitted : StoreCreate(o)
        \/ \E r \in inbox : Accept(r) \/ Discard(r)
        \/ \E e \in Envs : \/ Cleanup(e) \/ MetaRead(e) \/ MetaWrite(e) \/ Serve(e)
                           \/ FenceRegistration(e) \/ FenceRelease(e) \/ ReplaceRegistration(e)
                           \/ Resend(e) \/ NewCommand(e) \/ NewTombstone(e)
        \/ Crash \/ Acknowledge \/ SyncCache \/ Report \/ GiveUp \/ Judge

Spec == Init /\ [][Next]_vars

\* The environments are interchangeable: no action, initial state or property names one.
\* restore-cell-fence-two-environments-crash checks the model up to a permutation of
\* Envs (safety only, where TLC's symmetry reduction is sound).
EnvSymmetry == Permutations(Envs)

\* A bound of restore-cell-fence-two-environments-crash, and what it leaves out: after the
\* judgment, no agent session starts (Crash). Acknowledge already needs ~judged, so the
\* constraint removes only a crash after the judgment. The judgment is final and takes no
\* report after it (Report and Accept need ~judged); what still runs after it, the writes
\* held from before the loss, the operator, the restored API's commands and the fence of a
\* session already acknowledged, is kept. That configuration has one report: with two, and
\* both reductions, TLC passed 180,121,481 distinct states in 60 minutes on 5 CPUs with
\* 44,777,482 still on the queue at depth 14 (2026-12-26). A crash with two reports in two
\* environments is checked only by restore-cell-fence-two-environments-held.
NoNewSessionAfterJudgment == judged => /\ sessions' = sessions /\ ackSession' = ackSession

-----------------------------------------------------------------------------
\* No write of the old generation lands on an object the fence already holds.
NoOldWriteAfterFence == ~oldAfterFence

\* restoreGeneration never goes down on a stored object, whatever wrote it.
GenerationNeverDown ==
    [][\A e \in Envs : /\ reg'[e].gen >= reg[e].gen
                       /\ (Stored(rel[e]) /\ Stored(rel'[e])) => rel'[e].gen >= rel[e].gen]_vars

\* No environment is complete while its cell holds, or served, anything past the restored
\* database: a deletion it does not know, a placement epoch it does not know, or a newer
\* revision. Once the restored database holds the deletion too, what the cell served before
\* it no longer matters.
CompleteCellNotAhead ==
    \A e \in Envs : verdict[e] = "complete" =>
        /\ reg[e].tomb => restDel[e]
        /\ ~restDel[e] => reg[e].ep <= restEp[e]
        /\ (sent[e] = 0 /\ ~restDel[e]) =>
               /\ (rel[e].st = "live" => rel[e].rev <= restRev[e])
               /\ served[e] <= restRev[e]

\* The verdict, written apart from Agrees: complete exactly when a report was taken and it
\* shows nothing the restored database does not hold; RecoveryRequired without a report.
ExactVerdict ==
    judged => \A e \in Envs :
        (verdict[e] = "complete") =
            /\ accepted
            /\ ~(evidence[e].tomb /\ ~restDel[e])
            /\ ~(evidence[e].rev > restRev[e])
            /\ ~(evidence[e].ep > restEp[e])

\* No fencing write and no write of the new generation is refused.
NewGenerationAdmitted == ~refused

\* The operator never serves a release that holds only the fence.
FenceOnlyNeverServed == \A e \in Envs : served[e] >= 0

\* A revision the restored API sent stays in the release.
SentStays ==
    \A e \in Envs : (sent[e] > 0 /\ ~refused) =>
        rel[e].st = "live" /\ rel[e].rev >= sent[e]

\* Witnesses, which the safe model must violate.
\* One environment complete and another RecoveryRequired after the same restore.
MixedVerdictUnreached ==
    ~(\E e, f \in Envs : verdict[e] = "complete" /\ verdict[f] = "required")
\* A crash in the middle of the fence, then the report of the next session taken.
AcceptedAfterPartialCrashUnreached == ~(accepted /\ acceptedSession = 2 /\ partialAtCrash)
\* An environment with no release before the restore comes out complete.
AbsentNeverComplete == \A e \in Envs : ~(verdict[e] = "complete" /\ rel[e].st # "live" /\ ~restDel[e] /\ sent[e] = 0)
\* The restored API sends the deletion it holds and the cell did not report.
NewTombstoneUnreached == \A e \in Envs : ~(verdict[e] = "complete" /\ ~evidence[e].tomb /\ reg[e].tomb)
\* An orphan is stored under a gone namespace.
OrphanUnreached == \A e \in Envs : rel[e].st # "orphan"
=============================================================================
