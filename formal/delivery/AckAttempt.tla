---------------------------- MODULE AckAttempt ----------------------------
(***************************************************************************)
(* One delivery attempt of the command outbox (#1064).                    *)
(*                                                                         *)
(* An agent claims the command under a lease, writes the resource, reads   *)
(* it back and replies with the lease it held, the resource UID and the   *)
(* digest it read. The lease can expire and be claimed again; a reply can *)
(* be lost. DeliveryProtocol.tla abstracts all of this as a read-back of   *)
(* the key a cell holds; this model checks the three checks that make the *)
(* abstraction sound. UID 1 and digest 1 are the expected ones, bound when *)
(* the command was created; the binding of the UID after the first CREATE *)
(* is not modeled.                                                         *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
    CheckUID,     \* the reply must name the expected resource UID
    CheckDigest,  \* ... and the digest of the expected manifests
    CheckLease    \* ... and the lease the API holds for this attempt

VARIABLES lease, written, reply, acknowledged

v == <<lease, written, reply, acknowledged>>
Empty == <<0, 0, 0>>
\* Lease 1 is the first claim, 2 means it expired, 3 is the second claim.
Claimed == lease \in {1, 3}

Init ==
    /\ lease = 0 /\ written = FALSE
    /\ reply = Empty /\ acknowledged = FALSE

Claim ==
    /\ lease \in {0, 2} /\ ~acknowledged
    /\ lease' = lease + 1
    /\ UNCHANGED <<written, reply, acknowledged>>

Expire ==
    /\ lease = 1 /\ ~acknowledged
    /\ lease' = 2
    /\ UNCHANGED <<written, reply, acknowledged>>

Write ==
    /\ Claimed /\ ~written
    /\ written' = TRUE
    /\ UNCHANGED <<lease, reply, acknowledged>>

Read(u, d) ==
    /\ Claimed /\ written /\ reply = Empty /\ ~acknowledged
    /\ reply' = <<lease, u, d>>
    /\ UNCHANGED <<lease, written, acknowledged>>

Lose ==
    /\ reply # Empty
    /\ reply' = Empty
    /\ UNCHANGED <<lease, written, acknowledged>>

Accept ==
    /\ Claimed /\ reply # Empty /\ ~acknowledged
    /\ CheckLease => reply[1] = lease
    /\ CheckUID => reply[2] = 1
    /\ CheckDigest => reply[3] = 1
    /\ acknowledged' = TRUE
    /\ UNCHANGED <<lease, written, reply>>

Next ==
    \/ Claim \/ Expire \/ Write \/ Lose \/ Accept
    \/ \E u, d \in {1, 2} : Read(u, d)

Spec == Init /\ [][Next]_v

LiveSpec ==
    Spec /\ WF_v(Claim) /\ WF_v(Write)
         /\ WF_v(Lose) /\ SF_v(Read(1, 1)) /\ SF_v(Accept)

\* The API acknowledges only a reply of the attempt that holds the lease, for
\* the expected resource and manifests, after the write.
AckSound ==
    [][(~acknowledged /\ acknowledged') =>
       (written /\ reply = <<lease, 1, 1>> /\ Claimed)]_v

EventuallyAcked == <>acknowledged
=============================================================================
