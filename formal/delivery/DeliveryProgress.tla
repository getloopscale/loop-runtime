--------------------------- MODULE DeliveryProgress ---------------------------
(***************************************************************************)
(* Progress of the delivery protocol (#1062).                              *)
(*                                                                         *)
(* Assumptions: the API stops changing intent once MaxRev is reached;      *)
(* health stops flapping after MaxFlaps losses per cell; every step of the *)
(* agents, the current operator leaders and the API is weakly fair, except *)
(* in DownCells, which never take a step again. Stale leaders, replays and *)
(* Degrade have no fairness: they may happen late or never.               *)
(***************************************************************************)
EXTENDS DeliveryProtocol

CONSTANT DownCells  \* cells that are permanently unreachable

Up == Cells \ DownCells

Fairness ==
    /\ WF_vars(Receive) /\ WF_vars(Activate) /\ WF_vars(ConfirmDeleted) /\ WF_vars(Retire)
    /\ \A c \in Up :
         /\ WF_vars(WriteLatest(c)) /\ WF_vars(Ack(c)) /\ WF_vars(StartApply(c))
         /\ WF_vars(BecomeReady(c)) /\ WF_vars(WriteTomb(c)) /\ WF_vars(RemoveCR(c))
         /\ \A o \in Objs : WF_vars(ApplyChild(c, o, FALSE)) /\ WF_vars(Prune(c, o))
                            /\ WF_vars(DeleteChild(c, o))

LiveSpec == Spec /\ Fairness

Clean(c) == ~cr[c].exists /\ \A o \in Objs : ~objs[c][o].exists

\* The latest intent ends up active and stays so, with nothing left behind.
Converges ==
    <>[](desired.deleting \/
         /\ active.rev = desired.rev /\ active.cell = desired.cell
         /\ toRetire = {} /\ pending = {}
         /\ \A o \in Objs : objs[desired.cell][o].exists <=> o \in Need(desired.rev)
         /\ \A c \in Cells \ {desired.cell} : Clean(c))

\* A deletion always completes.
DeletionCompletes == desired.deleting ~> desired.gone
=============================================================================
