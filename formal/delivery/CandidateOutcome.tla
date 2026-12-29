---------------------------- MODULE CandidateOutcome ----------------------------
\* How a cell learns the API's decision on its candidate through one slot of the
\* release (status.candidateOutcome), between three actors:
\*
\*   the API     issues the environment's revisions one operation at a time and
\*               ends each operation: activated, or ended without activating it
\*               (delivery_finish_operation, delivery_candidate_outcomes);
\*   the agent   writes the release's spec, and records in the slot the terminal
\*               outcome of the spec's revision (deliveryagent outcome.go);
\*   the operator admits the spec's revision (status.intent), prepares it as its
\*               one candidate, and confirms or gives up the candidate on the
\*               slot (releaseapply Settle).
\*
\* ApplyDesign.tla abstracts the slot into the cell's Requery. This model checks
\* the handshake that refines it: the slot holds one outcome, so the agent must
\* never replace an outcome the operator's candidate still waits on, and must
\* never replace a candidate's revision before its outcome is recorded.
\*
\* Every write of the agent and the operator is conditional on the
\* resourceVersion it read (an API server compare-and-swap), so each action below
\* is atomic on the state it reads. A crash of either loses nothing: neither keeps
\* state of its own, and the next pass reads again.
\*
\* The guards, each a constant so a configuration can turn one off:
\*   GRecordFirst   the agent replaces an admitted revision only once its
\*                  outcome is in the slot (Agent.deliver, recordReplaced)
\*   GAdmittedOnly  the agent records the outcome of an admitted revision only
\*                  (admitted in outcome.go)
\*   GSettleFirst   the operator admits a new revision only once it holds no
\*                  other candidate (Settle before Admit in Reconcile)
EXTENDS Naturals

CONSTANTS MaxRev, GRecordFirst, GAdmittedOnly, GSettleFirst

Revs == 1..MaxRev
None == [rev |-> 0, out |-> "none"]

VARIABLES
  issued,    \* the latest revision the API delivered a command for, 0 before any
  terminal,  \* how the API ended each revision's operation: none, active, ended
  spec,      \* the revision the release's spec names, 0 before the release
  slot,      \* the release's candidateOutcome
  intent,    \* the revision the operator admitted, 0 before any
  cand,      \* the operator's candidate, 0 for none
  conf,      \* the operator's confirmed revision
  gaveUp     \* the revisions the operator gave up

vars == <<issued, terminal, spec, slot, intent, cand, conf, gaveUp>>

TypeOK ==
  /\ issued \in 0..MaxRev /\ spec \in 0..MaxRev /\ intent \in 0..MaxRev
  /\ cand \in 0..MaxRev /\ conf \in 0..MaxRev /\ gaveUp \subseteq Revs
  /\ terminal \in [Revs -> {"none", "active", "ended"}]
  /\ slot \in [rev: 0..MaxRev, out: {"none", "active", "ended"}]

Init ==
  /\ issued = 0 /\ terminal = [r \in Revs |-> "none"] /\ spec = 0 /\ slot = None
  /\ intent = 0 /\ cand = 0 /\ conf = 0 /\ gaveUp = {}

\* The API starts the next operation only once the one before ended.
ApiIssue ==
  /\ issued < MaxRev /\ IF issued = 0 THEN TRUE ELSE terminal[issued] # "none"
  /\ issued' = issued + 1
  /\ UNCHANGED <<terminal, spec, slot, intent, cand, conf, gaveUp>>

\* The API activates the revision only on a certification of the cell, which
\* reports it Ready: the operator prepared it as its candidate.
ApiActivate ==
  /\ issued # 0 /\ terminal[issued] = "none" /\ cand = issued /\ spec = issued
  /\ terminal' = [terminal EXCEPT ![issued] = "active"]
  /\ UNCHANGED <<issued, spec, slot, intent, cand, conf, gaveUp>>

\* The API ends the operation without an activation at any point: a failure, the
\* progress deadline, a cancellation.
ApiEnd ==
  /\ issued # 0 /\ terminal[issued] = "none"
  /\ terminal' = [terminal EXCEPT ![issued] = "ended"]
  /\ UNCHANGED <<issued, spec, slot, intent, cand, conf, gaveUp>>

Admitted == spec # 0 /\ intent = spec

\* The agent, or its reporter, records the terminal outcome of the spec's revision.
Record ==
  /\ spec # 0 /\ terminal[spec] # "none" /\ slot.rev # spec
  /\ GAdmittedOnly => Admitted
  /\ slot' = [rev |-> spec, out |-> terminal[spec]]
  /\ UNCHANGED <<issued, terminal, spec, intent, cand, conf, gaveUp>>

\* The agent writes the newer revision the API delivered.
AgentWrite ==
  /\ spec < issued
  /\ GRecordFirst => (~Admitted \/ slot.rev = spec)
  /\ spec' = issued
  /\ UNCHANGED <<issued, terminal, slot, intent, cand, conf, gaveUp>>

\* Settle: the candidate whose outcome the slot holds is confirmed or given up.
OpSettle ==
  /\ cand # 0 /\ slot.rev = cand
  /\ IF slot.out = "active"
       THEN conf' = cand /\ gaveUp' = gaveUp
       ELSE gaveUp' = gaveUp \cup {cand} /\ conf' = conf
  /\ cand' = 0
  /\ UNCHANGED <<issued, terminal, spec, slot, intent>>

\* Admit: the operator records the spec's revision as its intent.
OpAdmit ==
  /\ spec # 0 /\ intent < spec
  /\ GSettleFirst => cand \in {0, spec}
  /\ intent' = spec
  /\ UNCHANGED <<issued, terminal, spec, slot, cand, conf, gaveUp>>

\* Prepare: the admitted revision becomes the candidate, unless it ended
\* (RevisionEnded) or was given up.
OpPrepare ==
  /\ Admitted /\ cand = 0 /\ spec \notin gaveUp /\ spec > conf
  /\ ~(slot.rev = spec /\ slot.out = "ended")
  /\ cand' = spec
  /\ UNCHANGED <<issued, terminal, spec, slot, intent, conf, gaveUp>>

Next == ApiIssue \/ ApiActivate \/ ApiEnd \/ Record \/ AgentWrite \/ OpSettle \/ OpAdmit \/ OpPrepare

Spec == Init /\ [][Next]_vars
  /\ WF_vars(ApiIssue) /\ WF_vars(ApiEnd) /\ WF_vars(Record) /\ WF_vars(AgentWrite)
  /\ WF_vars(OpSettle) /\ WF_vars(OpAdmit) /\ WF_vars(OpPrepare)

\* The cell never gives up a revision the API activated, and confirms only one.
NoAbandonedActivation == \A r \in gaveUp : terminal[r] # "active"
ConfirmedIsActive == conf # 0 => terminal[conf] = "active"

\* A candidate whose operation ended is resolved: the slot never loses the
\* outcome it waits on.
Resolves == \A r \in Revs : (cand = r /\ terminal[r] # "none") ~> (cand # r)

\* Delivery does not stall: the last revision reaches the spec.
Delivers == <>(spec = MaxRev)
=============================================================================
