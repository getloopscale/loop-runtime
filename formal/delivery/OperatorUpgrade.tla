--------------------------- MODULE OperatorUpgrade ---------------------------
(***************************************************************************)
(* Operator upgrade and downgrade in the middle of a rollout (phase 8 of   *)
(* #1062, plan section 7).                                                 *)
(*                                                                         *)
(* One EnvironmentRelease in a cell. The API writes its spec: a revision   *)
(* with an immutable snapshot of normalized manifests and the operator     *)
(* level the snapshot requires (operatorLevel). Revisions that require     *)
(* level 2 roll out as a canary. At each step the operator binds one       *)
(* AnalysisRun to the step in the status, waits for it to pass, persists  *)
(* the next step, then moves the candidate's traffic weight to it.        *)
(* Operator level 1 knows no canary: its Go type of the status has no     *)
(* canary fields. Levels 2 and 3 both run the canary. The resource keeps  *)
(* one API version (runtime.getloopscale.com/v1); the operator levels     *)
(* differ in the fields their types know.                                 *)
(*                                                                         *)
(* The leader changes level at any time, back and forth (an upgrade, a    *)
(* rollback of the operator's Deployment), up to MaxHandoffs times. A new *)
(* leader keeps nothing from the previous one but what the cluster        *)
(* stores, and starts by setting the weight from the stored step. A stale *)
(* leader writing after the handoff is the writer generation's case       *)
(* (ChildWrites, ApplyDesign) and is not repeated here. The steps of the  *)
(* canary's routing and the certification of each step are ApplyDesign's; *)
(* this model keeps what an operator level can lose or reinterpret.       *)
(* Not modeled: a second API version of the CRD and its conversion (the   *)
(* resource has one), and children beyond the pod template and the weight.*)
(*                                                                         *)
(* Each Check* constant switches one guard. The safe model sets all of     *)
(* them; each mutant clears one and must produce a counterexample.        *)
(* Run every model with formal/delivery/check.sh.                          *)
(***************************************************************************)
EXTENDS Integers

CONSTANTS
    MaxRev,           \* bound on revisions
    MaxStep,          \* canary steps; weight MaxStep is all the traffic
    MaxHandoffs,      \* bound on leader changes between levels
    CheckLossless,    \* a status write keeps the fields its writer does not know
    CheckRequired,    \* an operator below the snapshot's level does not act on it
    CheckPersistFirst,\* the step is persisted before the weight moves
    CheckVerbatim,    \* the pod template is the snapshot's, whatever the operator level
    CheckAnalysisWeight \* a step's analysis starts only at that step's weight

Levels == 1..3
NoRun == -1

VARIABLES
    stored,    \* the EnvironmentRelease as etcd holds it: rev, req, step, analysis, passed
    template,  \* pod template applied: the revision whose snapshot it is, 0 for none
    weight,    \* traffic weight of the current revision's candidate
    leader,    \* level of the operator that leads
    fresh,     \* the leader took over and has not set the weight yet
    handoffs,  \* leader changes so far
    created,   \* ghost: AnalysisRuns created for each step of the current revision
    midway     \* ghost: the latest handoff came while the current canary was between steps

vars == <<stored, template, weight, leader, fresh, handoffs, created, midway>>

\* analysis: the step whose AnalysisRun the status binds, NoRun for none;
\* passed: the step whose AnalysisRun passed, NoRun for none.
NewStored(rev, req) == [rev |-> rev, req |-> req, step |-> 0, analysis |-> NoRun, passed |-> NoRun]

Init ==
    /\ stored = NewStored(1, 2)
    /\ template = 0
    /\ weight = 0
    /\ leader = 2
    /\ fresh = FALSE
    /\ handoffs = 0
    /\ created = [s \in 0..MaxStep |-> 0]
    /\ midway = FALSE

Canary == stored.req = 2
RunsCanary == leader >= 2

\* The template an operator of level v applies for the revision. With
\* CheckVerbatim it is the snapshot; without, the operator adds a default of
\* its own level, a different template for the same revision.
Render(v) == IF CheckVerbatim THEN stored.rev ELSE 10 * stored.rev + v

\* The leader may act on the revision.
Supports == CheckRequired => leader >= stored.req

-----------------------------------------------------------------------------
(* The API. *)

NewRevision ==
    /\ stored.rev < MaxRev
    /\ \E req \in {1, 2} : stored' = NewStored(stored.rev + 1, req)
    /\ weight' = 0 /\ midway' = FALSE /\ created' = [s \in 0..MaxStep |-> 0]
    /\ UNCHANGED <<template, leader, fresh, handoffs>>

-----------------------------------------------------------------------------
(* The leading operator. *)

ApplyTemplate ==
    /\ Supports /\ template # Render(leader)
    /\ template' = Render(leader)
    /\ UNCHANGED <<stored, weight, leader, fresh, handoffs, created, midway>>

\* A revision without a canary, or any revision for an operator that runs no
\* canary, takes all the traffic once its template is applied.
Direct ==
    /\ Supports /\ (~Canary \/ ~RunsCanary)
    /\ template = Render(leader) /\ weight # MaxStep
    /\ weight' = MaxStep
    /\ UNCHANGED <<stored, template, leader, fresh, handoffs, created, midway>>

CanaryReady == Supports /\ Canary /\ RunsCanary /\ ~fresh /\ template = Render(leader)

\* The AnalysisRun of the current step is created once its binding is stored.
\* The step's analysis judges the traffic at that step's weight.
StartAnalysis ==
    /\ CanaryReady /\ stored.step < MaxStep /\ stored.analysis # stored.step
    /\ CheckAnalysisWeight => weight = stored.step
    /\ stored' = [stored EXCEPT !.analysis = stored.step]
    /\ created' = [created EXCEPT ![stored.step] = @ + 1]
    /\ UNCHANGED <<template, weight, leader, fresh, handoffs, midway>>

AnalysisPasses ==
    /\ CanaryReady /\ stored.analysis = stored.step /\ stored.passed # stored.step
    /\ stored' = [stored EXCEPT !.passed = stored.step]
    /\ UNCHANGED <<template, weight, leader, fresh, handoffs, created, midway>>

\* The canary's next step, once the step's AnalysisRun passed. With
\* CheckPersistFirst the step is stored first and the weight follows (Move);
\* without, the weight moves first and the step is stored after (Persist).
Advance ==
    /\ CanaryReady /\ stored.step < MaxStep /\ weight = stored.step
    /\ stored.analysis = stored.step /\ stored.passed = stored.step
    /\ IF CheckPersistFirst
       THEN /\ stored' = [stored EXCEPT !.step = @ + 1]
            /\ UNCHANGED weight
       ELSE /\ weight' = stored.step + 1
            /\ UNCHANGED stored
    /\ UNCHANGED <<template, leader, fresh, handoffs, created, midway>>

Persist ==
    /\ ~CheckPersistFirst /\ CanaryReady /\ weight = stored.step + 1
    /\ stored' = [stored EXCEPT !.step = weight]
    /\ UNCHANGED <<template, weight, leader, fresh, handoffs, created, midway>>

\* The running leader moves the weight to the stored step.
Move ==
    /\ CanaryReady /\ weight < stored.step
    /\ weight' = stored.step
    /\ UNCHANGED <<stored, template, leader, fresh, handoffs, created, midway>>

\* A leader that took over sets the weight from the stored step.
Recover ==
    /\ fresh
    /\ IF Supports /\ Canary /\ RunsCanary /\ template = Render(leader)
       THEN weight' = stored.step
       ELSE UNCHANGED weight
    /\ fresh' = FALSE
    /\ UNCHANGED <<stored, template, leader, handoffs, created, midway>>

\* Any leader writes the status (conditions, a diagnosis such as an operator
\* below the snapshot's level). With CheckLossless the write applies only the
\* fields its writer owns (server-side apply), so level 1 keeps the canary
\* fields it does not know; without it, level 1 updates the whole status from
\* its own type, and the canary fields are dropped.
WriteStatus ==
    /\ leader = 1 /\ ~CheckLossless
    /\ stored # NewStored(stored.rev, stored.req)
    /\ stored' = NewStored(stored.rev, stored.req)
    /\ UNCHANGED <<template, weight, leader, fresh, handoffs, created, midway>>

-----------------------------------------------------------------------------
(* Upgrade and downgrade. *)

Handoff ==
    /\ handoffs < MaxHandoffs
    /\ \E v \in Levels \ {leader} : leader' = v
    /\ fresh' = TRUE
    /\ handoffs' = handoffs + 1
    /\ midway' = (Canary /\ 0 < stored.step /\ stored.step < MaxStep)
    /\ UNCHANGED <<stored, template, weight, created>>

Next ==
    \/ NewRevision \/ ApplyTemplate \/ Direct \/ StartAnalysis \/ AnalysisPasses
    \/ Advance \/ Persist \/ Move \/ Recover \/ WriteStatus \/ Handoff

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety properties. *)

\* The candidate takes traffic only on the pod template that is the current
\* revision's snapshot: no operator level renders it again.
SnapshotServed == weight > 0 => template = stored.rev

\* Within a revision, neither the stored step nor the candidate's weight goes
\* back: a handoff does not restart the canary.
CanaryMonotone ==
    [][stored'.rev = stored.rev =>
         (stored'.step >= stored.step /\ weight' >= weight)]_vars

\* Each step's analysis runs once: no handoff starts it again.
AnalysisOnce == \A s \in 0..MaxStep : created[s] <= 1

\* A step's analysis passed only on traffic at that step's weight or more.
AnalyzedAtWeight == stored.passed <= weight

\* A canary's candidate never takes more traffic than the step stored for it.
WeightWithinStep == Canary => weight <= stored.step

TypeOK ==
    /\ stored.rev \in 1..MaxRev /\ stored.req \in {1, 2} /\ stored.step \in 0..MaxStep
    /\ stored.analysis \in {NoRun} \cup 0..MaxStep /\ stored.passed \in {NoRun} \cup 0..MaxStep
    /\ weight \in 0..MaxStep /\ leader \in Levels /\ fresh \in BOOLEAN
    /\ handoffs \in 0..MaxHandoffs /\ midway \in BOOLEAN
    /\ template \in Nat /\ created \in [0..MaxStep -> Nat]

-----------------------------------------------------------------------------
(* Witnesses: each must be violated, which shows the safe model reaches the  *)
(* case within the bounds.                                                   *)

\* Two handoffs or more, the latest to level 3 while the canary was between
\* steps; level 3 took over and the canary still ends with all the traffic on
\* the candidate.
CanaryAcrossHandoffsUnreached ==
    ~(midway /\ handoffs >= 2 /\ Canary /\ weight = MaxStep /\ stored.step = MaxStep
      /\ leader = 3 /\ ~fresh)
=============================================================================
