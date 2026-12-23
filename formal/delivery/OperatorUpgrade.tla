--------------------------- MODULE OperatorUpgrade ---------------------------
(***************************************************************************)
(* Operator upgrade and downgrade in the middle of a rollout (phase 8 of   *)
(* #1062, plan section 7).                                                 *)
(*                                                                         *)
(* One EnvironmentRelease in a cell. The API writes its spec: a revision   *)
(* with an immutable snapshot of normalized manifests and the operator     *)
(* level the snapshot requires (operatorLevel). Revisions that require     *)
(* level 2 roll out as a canary: the operator persists the canary step in  *)
(* the status, then moves the candidate's traffic weight to that step.    *)
(* Operator level 1 knows no canary: its Go type of the status has no     *)
(* step field. The resource keeps one API version                         *)
(* (runtime.getloopscale.com/v1); the two operator levels differ in the   *)
(* fields their types know.                                               *)
(*                                                                         *)
(* The leader changes version at any time, back and forth (an upgrade, a  *)
(* rollback of the operator's Deployment), up to MaxHandoffs times; a new *)
(* leader keeps nothing from the previous one but what the cluster        *)
(* stores. A stale leader writing after the handoff is the writer         *)
(* generation's case (ChildWrites, ApplyDesign) and is not repeated here. *)
(* Not modeled: removing a version from the CRD while objects are stored  *)
(* in it (the install refuses a CRD whose served versions leave out one   *)
(* of status.storedVersions), and the children beyond the pod template    *)
(* and the weight.                                                         *)
(*                                                                         *)
(* Each Check* constant switches one guard. The safe model sets all of     *)
(* them; each mutant clears one and must produce a counterexample.        *)
(* Run every model with formal/delivery/check.sh.                          *)
(***************************************************************************)
EXTENDS Integers

CONSTANTS
    MaxRev,           \* bound on revisions
    MaxStep,          \* canary steps; weight MaxStep is all the traffic
    MaxHandoffs,      \* bound on leader changes between versions
    CheckLossless,    \* a status write keeps the fields its writer does not know
    CheckRequired,    \* an operator older than the snapshot requires does not act on it
    CheckPersistFirst,\* the step is persisted before the weight moves
    CheckVerbatim     \* the pod template is the snapshot's, whatever the operator version

VARIABLES
    stored,    \* the EnvironmentRelease as etcd holds it: rev, required version, step
    template,  \* pod template applied: the revision whose snapshot it is, 0 for none
    weight,    \* traffic weight of the current revision's candidate
    leader,    \* version of the operator that leads
    handoffs,  \* leader changes so far
    midway     \* ghost: a handoff happened while the current canary was between steps

vars == <<stored, template, weight, leader, handoffs, midway>>

Init ==
    /\ stored = [rev |-> 1, req |-> 2, step |-> 0]
    /\ template = 0
    /\ weight = 0
    /\ leader = 2
    /\ handoffs = 0
    /\ midway = FALSE

Canary == stored.req = 2

\* The template an operator of version v applies for the revision. With
\* CheckVerbatim it is the snapshot; without, the operator adds a default of
\* its own version, a different template for the same revision.
Render(v) == IF CheckVerbatim THEN stored.rev ELSE 10 * stored.rev + v

\* The leader may act on the revision.
Supports == CheckRequired => leader >= stored.req

-----------------------------------------------------------------------------
(* The API. *)

NewRevision ==
    /\ stored.rev < MaxRev
    /\ \E req \in {1, 2} : stored' = [rev |-> stored.rev + 1, req |-> req, step |-> 0]
    /\ weight' = 0 /\ midway' = FALSE
    /\ UNCHANGED <<template, leader, handoffs>>

-----------------------------------------------------------------------------
(* The leading operator. *)

ApplyTemplate ==
    /\ Supports /\ template # Render(leader)
    /\ template' = Render(leader)
    /\ UNCHANGED <<stored, weight, leader, handoffs, midway>>

\* A revision without a canary, or any revision for an operator that knows no
\* canary, takes all the traffic once its template is applied.
Direct ==
    /\ Supports /\ (~Canary \/ leader = 1)
    /\ template = Render(leader) /\ weight # MaxStep
    /\ weight' = MaxStep
    /\ UNCHANGED <<stored, template, leader, handoffs, midway>>

\* The canary's next step. With CheckPersistFirst the step is stored first and
\* the weight follows from it (Follow); without, the weight moves first and the
\* step is stored after (Persist).
Advance ==
    /\ Supports /\ Canary /\ leader = 2 /\ template = Render(leader)
    /\ stored.step < MaxStep /\ weight = stored.step
    /\ IF CheckPersistFirst
       THEN /\ stored' = [stored EXCEPT !.step = @ + 1]
            /\ UNCHANGED weight
       ELSE /\ weight' = stored.step + 1
            /\ UNCHANGED stored
    /\ UNCHANGED <<template, leader, handoffs, midway>>

Persist ==
    /\ ~CheckPersistFirst /\ Canary /\ leader = 2 /\ weight = stored.step + 1
    /\ stored' = [stored EXCEPT !.step = weight]
    /\ UNCHANGED <<template, weight, leader, handoffs, midway>>

\* A leader that starts sets the weight to the stored step.
Follow ==
    /\ Supports /\ Canary /\ leader = 2 /\ template = Render(leader)
    /\ weight # stored.step
    /\ weight' = stored.step
    /\ UNCHANGED <<stored, template, leader, handoffs, midway>>

\* Any leader writes the status (conditions, a diagnosis such as an operator
\* too old for the snapshot). With CheckLossless the write applies only the
\* fields its writer owns (server-side apply), so version 1 keeps the step it
\* does not know; without it, version 1 updates the whole status from its own
\* type, which has no step, and the step is dropped.
WriteStatus ==
    /\ leader = 1 /\ stored.step # 0 /\ ~CheckLossless
    /\ stored' = [stored EXCEPT !.step = 0]
    /\ UNCHANGED <<template, weight, leader, handoffs, midway>>

-----------------------------------------------------------------------------
(* Upgrade and downgrade. *)

Handoff ==
    /\ handoffs < MaxHandoffs
    /\ leader' = 3 - leader
    /\ handoffs' = handoffs + 1
    /\ midway' = (midway \/ (Canary /\ 0 < stored.step /\ stored.step < MaxStep))
    /\ UNCHANGED <<stored, template, weight>>

Next ==
    \/ NewRevision \/ ApplyTemplate \/ Direct \/ Advance \/ Persist \/ Follow
    \/ WriteStatus \/ Handoff

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety properties. *)

\* The applied pod template is the snapshot of a recorded revision: no
\* operator version renders it again (the snapshot does not change).
SnapshotApplied == template \in 0..stored.rev

\* Within a revision, neither the stored step nor the candidate's weight goes
\* back: a handoff does not restart the canary.
CanaryMonotone ==
    [][stored'.rev = stored.rev =>
         (stored'.step >= stored.step /\ weight' >= weight)]_vars

\* A canary's candidate never takes more traffic than the step stored for it.
WeightWithinStep == Canary => weight <= stored.step

TypeOK ==
    /\ stored.rev \in 1..MaxRev /\ stored.req \in {1, 2} /\ stored.step \in 0..MaxStep
    /\ weight \in 0..MaxStep /\ leader \in {1, 2} /\ handoffs \in 0..MaxHandoffs

-----------------------------------------------------------------------------
(* Witnesses: each must be violated, which shows the safe model reaches the  *)
(* case within the bounds.                                                   *)

\* An upgrade and a downgrade between canary steps, and the canary still ends
\* with all the traffic on the candidate.
CanaryAcrossHandoffsUnreached ==
    ~(midway /\ handoffs >= 2 /\ Canary /\ weight = MaxStep /\ stored.step = MaxStep)
=============================================================================
