--------------------------- MODULE DeliveryProgress ---------------------------
(***************************************************************************)
(* Progress of the delivery protocol (#1064).                              *)
(*                                                                         *)
(* Fairness says each actor keeps getting the chance to run its protocol   *)
(* step; it says nothing about the environment being kind. The hypotheses *)
(* about the environment are explicit constants of the model:              *)
(* - health stops flapping after MaxFlaps losses per cell;                *)
(* - contents outside BrokenSrcs become healthy once their children are   *)
(*   applied; contents in BrokenSrcs never do;                            *)
(* - cells outside LosableCells stay reachable; cells in it may be lost   *)
(*   for good, after which they take no step;                             *)
(* - the read-back links lose messages, but not every message forever     *)
(*   (strong fairness on delivery: a fair-lossy link).                    *)
(* Cancel is weakly fair: an operation that never settles reaches its     *)
(* deadline and is cancelled. Deploy, Move and Delete are user intents    *)
(* with no fairness. Replays, Degrade and losses have no fairness.        *)
(*                                                                         *)
(* Three scenarios, one configuration each:                               *)
(* - progress: every intent converges and every deletion completes;       *)
(* - progress-broken: a broken content is cancelled and the content that  *)
(*   served before comes back;                                            *)
(* - progress-cell-down: with a cell lost for good a deletion that needs  *)
(*   it never completes, and the safety invariants keep it pending;      *)
(* - without-retire-ahead: a cell that takes a retire only at the epoch   *)
(*   of its registration never takes the retire of a move, and the move  *)
(*   never converges.                                                     *)
(***************************************************************************)
EXTENDS DeliveryProtocol

Fairness ==
    /\ WF_vars(Receive) /\ WF_vars(Activate) /\ WF_vars(SettleEmpty)
    /\ WF_vars(Retire) /\ WF_vars(Cancel) /\ WF_vars(ReadRoute) /\ WF_vars(PublishRoute)
    /\ \A c \in Cells :
         /\ SF_vars(RecvAck(c)) /\ SF_vars(ConfirmDeleted(c))
         /\ WF_vars(WriteLatest(c)) /\ WF_vars(ReportHeld(c)) /\ WF_vars(StartApply(c))
         /\ WF_vars(BecomeReady(c)) /\ WF_vars(LearnSettled(c)) /\ WF_vars(WriteTomb(c))
         /\ WF_vars(RemoveCR(c)) /\ WF_vars(ReportDeleted(c))
         /\ \A o \in Objs : WF_vars(ApplyChild(c, o)) /\ WF_vars(Prune(c, o))
                            /\ WF_vars(DeleteChild(c, o))
         /\ WF_vars(CloseRegistry(c)) /\ WF_vars(DeleteNamespace(c)) /\ WF_vars(RegisterCell(c))
         /\ WF_vars(CreateNamespace(c)) /\ WF_vars(WriteRegTomb(c))

LiveSpec == Spec /\ Fairness

\* The latest intent settles and stays settled: the desired cell holds exactly
\* the children of the desired revision, knows it settled, and confirmed holding
\* it; the edge and the API agree on the route; no other cell holds anything.
Converged ==
    /\ Idle /\ toRetire = {} /\ pending = {}
    /\ acked[desired.cell] = DesiredKey
    /\ LET c == desired.cell
       IN /\ cr[c].exists /\ ~cr[c].deleting
          /\ KeyOf(cr[c]) = DesiredKey /\ cr[c].applied = DesiredKey
          /\ cr[c].ready /\ cr[c].keep = desired.rev
          /\ \A o \in Objs :
               objs[c][o] = IF o \in NeedRev(desired.rev) THEN desired.rev ELSE 0
          /\ IF src[desired.rev] = 0
             THEN active = NoActive /\ edge = None /\ routeAck = None
             ELSE /\ active = [rev |-> desired.rev, epoch |-> desired.epoch, cell |-> c]
                  /\ edge = c /\ routeAck = c
    /\ \A c \in Cells \ {desired.cell} : ~Holds(c)

Converges == <>[](desired.deleting \/ Converged)

\* A deletion always completes.
DeletionCompletes == desired.deleting ~> desired.gone

\* Every cell ends up confirming the newest command it was sent.
OutboxConverges ==
    <>[](\A c \in Cells : \A cmd \in LatestFor(c) : acked[c] = KeyOf(cmd))

\* Moves only: the environment returns to its first cell and converges there.
ReturnLiveSpec ==
    /\ ReturnSpec
    /\ WF_vars(Receive) /\ WF_vars(Activate) /\ WF_vars(Retire)
    /\ WF_vars(ReadRoute) /\ WF_vars(PublishRoute) /\ WF_vars(Move)
    /\ \A c \in Cells :
         /\ SF_vars(RecvAck(c)) /\ SF_vars(ConfirmDeleted(c))
         /\ WF_vars(WriteLatest(c)) /\ WF_vars(ReportHeld(c)) /\ WF_vars(StartApply(c))
         /\ WF_vars(BecomeReady(c)) /\ WF_vars(LearnSettled(c)) /\ WF_vars(WriteTomb(c))
         /\ WF_vars(RemoveCR(c)) /\ WF_vars(ReportDeleted(c))
         /\ \A o \in Objs : WF_vars(ApplyChild(c, o)) /\ WF_vars(Prune(c, o))
                            /\ WF_vars(DeleteChild(c, o))
         /\ WF_vars(RegisterCell(c)) /\ WF_vars(CreateNamespace(c))

ReturnCompletes == <>[](desired.epoch = MaxEpoch /\ Converged)
=============================================================================
