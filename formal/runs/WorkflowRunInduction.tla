------------------------- MODULE WorkflowRunInduction -------------------------
(***************************************************************************)
(* An inductive invariant of WorkflowRun.tla, for the constants of the     *)
(* deep profile: two pods, two attempts, two creates in flight, outputs, a *)
(* node cut off, outside deletions and late reports (induction.sh).        *)
(*                                                                         *)
(* TLC explores every reachable state, and the deep profile has too many   *)
(* of them to finish. Apalache checks three things instead, each over      *)
(* every state that satisfies IndInv, reachable or not:                    *)
(*                                                                         *)
(*   Init => IndInv                                                        *)
(*   IndInv /\ Next => IndInv'                                             *)
(*   IndInv => Safety, and IndInv /\ Next => each action property          *)
(*                                                                         *)
(* Together they say Safety holds in every reachable state, at any depth,  *)
(* for these constants. IndInv is the type of every variable, the safety   *)
(* properties themselves, and lemmas: facts that are true of every         *)
(* reachable state and that the safety properties need to be inductive.    *)
(* Each lemma says why it holds. Each one has a mutant that breaks it and  *)
(* is needed: IndInv without it is not inductive (configs.py,              *)
(* LEMMA_BREAKERS, and induction.sh).                                      *)
(***************************************************************************)
EXTENDS WorkflowRun

PodPhases == {"none", "created", "running", "succeeded", "failed", "refused"}
Conds == {"none", "complete", "failed"}

\* The type of every variable, as a set each one belongs to: Apalache reads it as the first
\* assignment of every variable when IndInv is the initial predicate.
TypeInv ==
    /\ st \in [Runs -> States]
    /\ reason \in [Runs -> {None, "resolved", "job", "deadline"}]
    /\ events \in [Runs -> 0..1]
    /\ cancelSeen \in [Runs -> BOOLEAN]
    /\ apiJob \in [Runs -> {0} \cup JobUIDs]
    /\ apiCond \in [Runs -> Conds]
    /\ apiLost \in [Runs -> BOOLEAN]
    /\ apiPod \in [Runs -> [Pods -> {None, "admitted", "succeeded", "failed", "lost"}]]
    /\ expired \in [Runs -> BOOLEAN]
    /\ intent \in [Runs -> [Pods -> {None, "open", "recorded", "sealed"}]]
    /\ intentLate \in BOOLEAN
    /\ recorded \in [Runs -> [Pods -> {None, "ok", "bad"}]]
    /\ recOrder \in [Runs -> [Pods -> 0..2]]
    /\ winner \in [Runs -> {None} \cup Pods]
    /\ reserved \in [Runs -> BOOLEAN]
    /\ successor \in {<<>>} \cup {<<r, p>> : r \in Runs, p \in Pods}
    /\ successors \in 0..1
    /\ validAtTimeout \in [Runs -> BOOLEAN]
    /\ provAtResolve \in [Runs -> BOOLEAN]
    /\ wrGone \in [Runs -> BOOLEAN]
    /\ crStop \in [Runs -> BOOLEAN]
    /\ crJob \in [Runs -> {0} \cup JobUIDs]
    /\ crCond \in [Runs -> Conds]
    /\ jobAt \in [Runs -> {0} \cup JobUIDs]
    /\ late \in [Runs -> {NoPhoto} \cup [held : {TRUE}, name : {0} \cup JobUIDs, adopted : BOOLEAN,
                                          stopped : BOOLEAN, of : {0} \cup JobUIDs,
                                          cond : Conds \cup {"unavailable"}]]
    /\ rd \in [Runs -> {NoRead} \cup [of : {0} \cup JobUIDs, adopted : BOOLEAN, stopped : BOOLEAN,
                                      status : Conds]]
    /\ created \in [Runs -> SUBSET JobUIDs]
    /\ createFlight \in [Runs -> 0..MaxCreates]
    /\ unsuspended \in [Runs -> SUBSET JobUIDs]
    /\ relFlight \in [Runs -> {0} \cup JobUIDs]
    /\ jobCond \in [JobUIDs \X Runs -> Conds]
    /\ pod \in [Runs -> [Pods -> PodPhases]]
    /\ podJob \in [Runs -> [Pods -> {0} \cup JobUIDs]]
    /\ admitResp \in [Runs -> [Pods -> {None, "grant", "refuse"}]]
    /\ dark \in [Runs -> [Pods -> BOOLEAN]]
    /\ darks \in 0..1
    /\ seen \in [Runs -> [Pods -> PodPhases \cup {"lost"}]]
    /\ upFlight \in [Runs -> [Pods -> SUBSET {"ok", "bad"}]]
    /\ object \in [Runs -> [Pods -> {None, "ok", "bad", "sealed", "tomb"}]]
    /\ sealFlight \in [Runs -> [Pods -> BOOLEAN]]
    /\ sealWon \in [Runs -> [Pods -> BOOLEAN]]

\* The action properties as predicates over one step: configs.py names each one <Name>Step
\* in ActionSafety (MCWorkflowRunInduction.tla), with the invariants in Safety.
StopPreservesProofStep == \A r \in Runs : Provable(r) /\ StopRun(r) => Provable(r)'
CollectPreservesProofStep == \A r \in Runs : Provable(r) /\ CollectJob(r) => Provable(r)'
StopInUnknownPreservesProofStep ==
    \A r \in Runs : st[r] = "Unknown" /\ wrGone[r] /\ Provable(r) /\ StopRun(r) => Provable(r)'
CancelChecksNameStep == \A r \in Runs : CancelConfirm(r) =>
    \/ jobAt[r] = 0
    \/ late[r].held /\ late[r].name = 0 /\ late[r].stopped /\ jobAt[r] \notin unsuspended[r]
LostChecksJobStep == \A r \in Runs : Lost(r) => jobAt[r] # apiJob[r] \/ wrGone[r]
LossIsRealStep == \A r \in Runs : ObserveLost(r) => CondSource(r) = "unavailable"

(***************************************************************************)
(* Lemmas about runs: what each state of a run implies about the rest.     *)
(***************************************************************************)

\* The second attempt does not exist yet: nothing of it was recorded, created or started.
AbsentIsEmpty ==
    /\ st["a1"] # "Absent"
    /\ st["a2"] # "Absent" => ~reserved["a1"]
    /\ \A r \in Runs : st[r] = "Absent" =>
        /\ reason[r] = None /\ events[r] = 0 /\ ~cancelSeen[r] /\ apiJob[r] = 0 /\ apiCond[r] = "none"
        /\ ~apiLost[r] /\ ~expired[r] /\ winner[r] = None /\ ~reserved[r]
        /\ ~wrGone[r] /\ ~crStop[r] /\ crJob[r] = 0 /\ crCond[r] = "none" /\ jobAt[r] = 0
        /\ late[r] = NoPhoto /\ rd[r] = NoRead /\ created[r] = {} /\ createFlight[r] = 0
        /\ unsuspended[r] = {} /\ relFlight[r] = 0
        /\ \A p \in Pods : pod[r][p] = "none" /\ ~dark[r][p]

\* What a run's state says about the API's record of it.
RunRecord ==
    \A r \in Runs :
        /\ reason[r] # None <=> st[r] = "Failed"
        /\ winner[r] # None <=> st[r] = "Succeeded"
        /\ cancelSeen[r] <=> st[r] \in {"Cancelling", "Cancelled"}
        /\ ~validAtTimeout[r] /\ ~provAtResolve[r]
        /\ st[r] \notin {"Absent", "Cancelled"} \cup Terminal => reserved[r]
        /\ ~reserved[r] => st[r] \in Terminal \cup {"Absent"}
        /\ st[r] = "Pending" => apiJob[r] = 0
        /\ st[r] = "Unknown" => apiJob[r] # 0 \/ wrGone[r]
        /\ st[r] \in {"Running", "AwaitingOutput", "Succeeded"} => apiJob[r] # 0
        /\ apiCond[r] # "none" => apiJob[r] # 0
        /\ apiLost[r] => apiJob[r] # 0
        /\ st[r] = "AwaitingOutput" \/ expired[r] => apiCond[r] = "complete"
        /\ expired[r] => st[r] \notin {"Absent", "Pending", "Running"}
        /\ successor = <<>> <=> successors = 0
        /\ successor # <<>> => successor[1] \in Runs /\ successor[2] \in Pods
        /\ st[r] = "Succeeded" <=> successor # <<>> /\ successor[1] = r
        /\ st[r] = "Succeeded" => successor[2] = winner[r]

(***************************************************************************)
(* Lemmas about Jobs: every UID the cell or the API holds is one the run   *)
(* created, at most the adopted one is ever released, and a condition is   *)
(* copied from the Job it belongs to.                                      *)
(***************************************************************************)

Uid(r, u) == u = 0 \/ u \in created[r]

JobIdentity ==
    \A r \in Runs :
        /\ Uid(r, jobAt[r]) /\ Uid(r, crJob[r]) /\ Uid(r, apiJob[r]) /\ Uid(r, relFlight[r])
        /\ unsuspended[r] \subseteq {crJob[r]} \cap created[r]
        /\ relFlight[r] \in {0, crJob[r]}
        /\ apiJob[r] \in {0, crJob[r]}
        /\ \A u \in JobUIDs : jobCond[<<u, r>>] # "none" => u \in unsuspended[r]
        /\ \A p \in Pods : podJob[r][p] = 0 \/ podJob[r][p] \in unsuspended[r]
        /\ crCond[r] # "none" => crJob[r] # 0 /\ crCond[r] = jobCond[<<crJob[r], r>>]
        /\ apiCond[r] # "none" => apiJob[r] # 0 /\ apiCond[r] = jobCond[<<apiJob[r], r>>]
        /\ rd[r] # NoRead =>
            /\ rd[r].of \in {0, crJob[r]}
            /\ rd[r].status # "none" => crJob[r] # 0 /\ rd[r].status = jobCond[<<crJob[r], r>>]
            /\ rd[r].adopted => crJob[r] # 0 \/ wrGone[r]
            /\ rd[r].stopped => crStop[r]
        /\ late[r] # NoPhoto =>
            /\ late[r].of \in {0, crJob[r]}
            /\ late[r].of = 0 => late[r].cond = "none"
            /\ late[r].of # 0 => late[r].cond \in {"none", "unavailable", jobCond[<<late[r].of, r>>]}
            /\ late[r].adopted => crJob[r] # 0 \/ wrGone[r]
            /\ late[r].stopped => crStop[r]
            /\ Uid(r, late[r].name)

(***************************************************************************)
(* Lemmas about pods: the process, what the cluster shows and what the API *)
(* holds move in one order.                                                *)
(***************************************************************************)

PodOrder ==
    /\ \A r \in Runs, p \in Pods, r2 \in Runs, p2 \in Pods :
        dark[r][p] => darks = 1 /\ (dark[r2][p2] => r2 = r /\ p2 = p)
    /\ \A r \in Runs, p \in Pods :
        /\ pod[r][p] = "none" <=> podJob[r][p] = 0
        /\ pod[r][p] = "none" => seen[r][p] = "none" /\ admitResp[r][p] = None /\ ~dark[r][p]
        /\ apiPod[r][p] # None <=> admitResp[r][p] = "grant"
        /\ pod[r][p] = "running" => admitResp[r][p] = "grant"
        /\ pod[r][p] = "refused" => admitResp[r][p] = "refuse"
        /\ pod[r][p] = "succeeded" => admitResp[r][p] = "grant"
        /\ dark[r][p] => seen[r][p] \in {"created", "running"}
        /\ ~dark[r][p] => seen[r][p] = pod[r][p] \/ (seen[r][p] = "lost" /\ pod[r][p] \in {"failed", "succeeded", "refused"})
        /\ dark[r][p] /\ seen[r][p] = "running" => pod[r][p] \in {"running", "succeeded", "failed"}
        /\ seen[r][p] = "succeeded" => pod[r][p] = "succeeded"
        /\ apiPod[r][p] = "admitted" => reserved[r] /\ st[r] # "Cancelled"
        /\ MayRun(r, p) => apiPod[r][p] = "admitted"
        /\ apiPod[r][p] \in {"succeeded", "failed", "lost"} => seen[r][p] = apiPod[r][p]

(***************************************************************************)
(* Lemmas about outputs: an intent, what the key holds and what the        *)
(* results service recorded.                                               *)
(***************************************************************************)

OutputOrder ==
    \A r \in Runs, p \in Pods :
        /\ intent[r][p] # None => apiPod[r][p] # None
        /\ object[r][p] # None \/ upFlight[r][p] # {} \/ sealFlight[r][p] => intent[r][p] # None
        /\ sealFlight[r][p] => Known(apiPod[r][p])
        /\ recorded[r][p] # None <=> intent[r][p] = "recorded"
        /\ recOrder[r][p] # 0 <=> recorded[r][p] # None
        /\ recorded[r][p] # None => object[r][p] \in {recorded[r][p], "tomb"}
        /\ recOrder[r][p] <= Cardinality({q \in Pods : recOrder[r][q] # 0})
        /\ \A q \in Pods : q # p /\ recOrder[r][p] # 0 => recOrder[r][p] # recOrder[r][q]
        /\ sealWon[r][p] <=> object[r][p] = "sealed"
        /\ object[r][p] = "tomb" => st[r] \in Terminal

(***************************************************************************)
(* Lemmas about a lost condition: once neither the Job nor the status      *)
(* holds it, nothing brings it back (a new create takes a new UID, and the *)
(* operator copies a condition only from the Job at the run's name).       *)
(***************************************************************************)

Unreadable(r, u) == jobAt[r] # u /\ (wrGone[r] \/ crJob[r] # u \/ crCond[r] = "none")

LossStaysReal ==
    \A r \in Runs :
        /\ apiLost[r] => Unreadable(r, apiJob[r])
        /\ late[r] # NoPhoto /\ late[r].cond = "unavailable" => late[r].of # 0 /\ Unreadable(r, late[r].of)
        \* A late report made once a Job was adopted, that did not show it at the name: the
        \* adopted Job was gone then, and is gone now.
        /\ late[r] # NoPhoto /\ late[r].adopted /\ ~wrGone[r] =>
            crJob[r] # 0 /\ (late[r].name = crJob[r] \/ jobAt[r] # crJob[r])

(***************************************************************************)
(* Lemmas about the stop: once a report made after the stop showed the     *)
(* run's name empty, the Job at the name is never a released one, and a   *)
(* release patch still in flight can only miss it. A create that lands     *)
(* later makes a Job with a new UID, which the stop keeps suspended.      *)
(***************************************************************************)

NameStaysUnreleased(r) == jobAt[r] \notin unsuspended[r] /\ (relFlight[r] = 0 \/ relFlight[r] # jobAt[r])

StopEmptied ==
    \A r \in Runs :
        /\ st[r] = "Cancelled" \/ (st[r] # "Absent" /\ ~reserved[r]) => crStop[r] /\ NameStaysUnreleased(r)
        /\ late[r] # NoPhoto /\ late[r].stopped /\ late[r].name = 0 => NameStaysUnreleased(r)

(***************************************************************************)
(* Lemmas about the winner: no output recorded before it can still win,    *)
(* whether its producer's outcome is known yet or not.                     *)
(***************************************************************************)

WinnerFirst ==
    \A r \in Runs : st[r] = "Succeeded" => winner[r] \in Pods /\ ~EarlierContender(r, winner[r])

Lemmas == WinnerFirst /\ StopEmptied /\ LossStaysReal /\ AbsentIsEmpty /\ RunRecord /\ JobIdentity /\ PodOrder /\ OutputOrder

\* IndInv == TypeInv /\ Safety /\ Lemmas is in MCWorkflowRunInduction.tla, with Safety.

\* Not a lemma: a consequence of IndInv that induction.sh checks (implied:AbsentIsInit). A run not
\* recorded yet holds, in every variable of its own, the value Init gives it. The liveness of a
\* second attempt rests on it (configs.py, runs-live-retry): from Retry on, the second run's steps
\* are a behavior of the model with one attempt.
AbsentIsInit ==
    \A r \in Runs : st[r] = "Absent" =>
        /\ reason[r] = None /\ events[r] = 0 /\ ~cancelSeen[r] /\ apiJob[r] = 0 /\ apiCond[r] = "none"
        /\ ~apiLost[r] /\ ~expired[r] /\ winner[r] = None /\ ~reserved[r]
        /\ ~validAtTimeout[r] /\ ~provAtResolve[r]
        /\ ~wrGone[r] /\ ~crStop[r] /\ crJob[r] = 0 /\ crCond[r] = "none" /\ jobAt[r] = 0
        /\ late[r] = NoPhoto /\ rd[r] = NoRead /\ created[r] = {} /\ createFlight[r] = 0
        /\ unsuspended[r] = {} /\ relFlight[r] = 0
        /\ \A u \in JobUIDs : jobCond[<<u, r>>] = "none"
        /\ \A p \in Pods :
            /\ apiPod[r][p] = None /\ intent[r][p] = None /\ recorded[r][p] = None /\ recOrder[r][p] = 0
            /\ pod[r][p] = "none" /\ podJob[r][p] = 0 /\ admitResp[r][p] = None /\ ~dark[r][p]
            /\ seen[r][p] = "none" /\ upFlight[r][p] = {} /\ object[r][p] = None
            /\ ~sealFlight[r][p] /\ ~sealWon[r][p]

=============================================================================
