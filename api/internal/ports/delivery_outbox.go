// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"errors"
	"time"
)

// The delivery outbox (#1094): the revisions of each environment and the commands that
// carry them to a cell. Each revision gets the next number of its environment; its
// snapshot and its command commit with it. One operation is in flight per environment
// until its terminal decision settles it. A cell's agent claims a pending command under a
// lease, and only the current claim may give the command back or fail it.

// DeliveryOperationKind is what asked for a delivery revision.
type DeliveryOperationKind string

const (
	DeliveryOperationDeploy        DeliveryOperationKind = "deploy"
	DeliveryOperationRollback      DeliveryOperationKind = "rollback"
	DeliveryOperationPromote       DeliveryOperationKind = "promote"
	DeliveryOperationScale         DeliveryOperationKind = "scale"
	DeliveryOperationDomain        DeliveryOperationKind = "domain"
	DeliveryOperationPause         DeliveryOperationKind = "pause"
	DeliveryOperationResume        DeliveryOperationKind = "resume"
	DeliveryOperationRemoveApp     DeliveryOperationKind = "remove_app"
	DeliveryOperationCompensation  DeliveryOperationKind = "compensation"
	DeliveryOperationMove          DeliveryOperationKind = "move"
	DeliveryOperationDelete        DeliveryOperationKind = "delete"
	DeliveryOperationRunDefinition DeliveryOperationKind = "run_definition"
)

// DeliveryCommandKind is what a command asks the cell to do.
type DeliveryCommandKind string

const (
	// DeliveryCommandApply writes the revision's EnvironmentRelease.
	DeliveryCommandApply DeliveryCommandKind = "apply"
	// DeliveryCommandRetire removes what the cell holds of the environment.
	DeliveryCommandRetire DeliveryCommandKind = "retire"
	// DeliveryCommandRebind writes no release: the agent reads back the release and the
	// status record, and its acknowledgement binds them. The outbox issues one when a status came
	// from a pair it has not bound.
	DeliveryCommandRebind DeliveryCommandKind = "rebind"
)

// DeliveryCommandState is where a command is in its life.
type DeliveryCommandState string

const (
	DeliveryCommandPending      DeliveryCommandState = "pending"
	DeliveryCommandAcknowledged DeliveryCommandState = "acknowledged"
	DeliveryCommandSuperseded   DeliveryCommandState = "superseded"
	DeliveryCommandFailed       DeliveryCommandState = "failed"
	// DeliveryCommandBlocked is a command whose key the cell holds with other manifests:
	// nothing delivers it again.
	DeliveryCommandBlocked DeliveryCommandState = "blocked"
)

var (
	// ErrDeliveryEnvironmentNotFound is returned for an environment UUID with no live
	// environment in the tenant.
	ErrDeliveryEnvironmentNotFound = errors.New("delivery environment not found")
	// ErrDeliveryOperationConflict is returned when an operation ID already recorded a
	// revision for another request.
	ErrDeliveryOperationConflict = errors.New("the operation ID already recorded a different request")
	// ErrDeliveryOperationInFlight is returned when another operation of the environment
	// has no terminal decision yet.
	ErrDeliveryOperationInFlight = errors.New("another operation of the environment is in flight")
	// ErrDeliveryOperationNotInFlight is returned when the operation to settle is not the
	// one in flight.
	ErrDeliveryOperationNotInFlight = errors.New("the operation is not the one in flight")
	// ErrDeliveryOperationNotSupported is returned for an operation kind the outbox does not
	// carry yet: a move needs its own commands, and a compensation needs the content that
	// was ACTIVE before the operation it cancels. It is also returned for a reply of the
	// wrong kind: an acknowledgement of a retire command, a confirmation of an apply.
	ErrDeliveryOperationNotSupported = errors.New("the outbox does not carry this operation kind yet")
	// ErrDeliveryEnvironmentDeleting is returned for a revision of an environment whose
	// deletion was recorded: a deletion is final.
	ErrDeliveryEnvironmentDeleting = errors.New("the delivery environment is being deleted")
	// ErrDeliveryNotCleaned is returned for a confirmation whose tomb is below the retire
	// command's epoch: the cell has not deleted what the command covers. The command stays
	// pending.
	ErrDeliveryNotCleaned = errors.New("the cell's tomb does not cover the retirement")
	// ErrDeliveryClaimNotCurrent is returned when a claim is not the current, unexpired
	// claim of a pending command of the cell: it expired, another claim replaced it, a
	// newer revision superseded the command, or the command belongs to another cell.
	ErrDeliveryClaimNotCurrent = errors.New("the claim is not the current claim of a pending command of this cell")
	// ErrDeliveryDigestDiverged is returned when the agent read back other manifests than
	// the command's under its key. The command is blocked.
	ErrDeliveryDigestDiverged = errors.New("the cell holds other manifests under the command's key")
	// ErrDeliveryUIDRetired is returned when an acknowledgement would bind a resource or a
	// record that an earlier binding replaced, or that a rebind did not find live.
	ErrDeliveryUIDRetired = errors.New("the resource or record UID was replaced and is retired")
	// ErrDeliveryStatusStale is returned for a status that will never be accepted: from a
	// retired resource or record, with a sequence not above the last one accepted under the
	// bound pair, of an older epoch, or of a key the cell never acknowledged and never will (a
	// blocked, superseded or unknown revision, or another digest). Nothing changes.
	ErrDeliveryStatusStale = errors.New("the status is from a retired UID or not newer than the last one accepted")
	// ErrDeliveryPairNotBound is returned for a status of a (resource, record) pair that is
	// not the bound one, where neither is retired. The API issued a rebind of the pair in the
	// same statement when a pair was bound and no command of the environment in the cell was
	// pending; otherwise the pending command's acknowledgement binds. Either way the binding
	// comes back through the outbox, and the agent drops the status.
	ErrDeliveryPairNotBound = errors.New("the status is not from the bound resource and record")
	// ErrDeliveryStatusAheadOfAck is returned for a status of the bound pair, of a key whose
	// apply command is still pending with that digest: the acknowledgement can still come. The agent keeps it and reports it again after the acknowledgement.
	ErrDeliveryStatusAheadOfAck = errors.New("the status is for a key the cell has not acknowledged")
	// ErrDeliveryInvalidRequest is returned for a claim, acknowledgement or status the
	// outbox refuses before any statement: an ID that is not a canonical UUID, an empty
	// cell or UID, a UID above 128 bytes, a number below its floor, a digest that is not a
	// hex SHA-256 or a negative delay. Sending it again cannot succeed.
	ErrDeliveryInvalidRequest = errors.New("the delivery request is malformed")
	// ErrDeliveryWorkerCallNotAlone is returned when the worker calls a delivery function
	// in a transaction that already wrote or locked a row. Each of the worker's calls runs
	// in a transaction of its own (migration 000098), so that no call holds a command or a
	// cell state while it waits for an environment's row.
	ErrDeliveryWorkerCallNotAlone = errors.New("the worker's delivery call does not run in a transaction of its own")
)

// DeliveryEnvironment is an environment as the delivery path names it.
type DeliveryEnvironment struct {
	UID            string
	TenantID       string
	ProjectID      string
	Environment    string
	CellID         string
	PlacementEpoch int64
	LastRevision   int64
}

// DeliveryRevisionRequest asks for a new revision of an environment, delivered to the cell
// the environment is placed in.
type DeliveryRevisionRequest struct {
	TenantID       string
	EnvironmentUID string
	// OperationID identifies the request: the same ID and digest get the revision already
	// recorded; the same ID with another digest is refused.
	OperationID   string
	OperationKind DeliveryOperationKind
	// RequestDigest is the hex SHA-256 of the canonical form of what was asked.
	RequestDigest string
	// Snapshot is the normalized content the cell must hold.
	Snapshot []byte
}

// DeliveryRevision is a recorded revision.
type DeliveryRevision struct {
	EnvironmentUID string
	Revision       int64
	PlacementEpoch int64
	CellID         string
	OperationID    string
	OperationKind  DeliveryOperationKind
	RequestDigest  string
	SnapshotDigest string
	// Replayed is true when the operation had already recorded this revision.
	Replayed bool
}

// DeliveryCommand is one command of the outbox.
type DeliveryCommand struct {
	ID             string
	TenantID       string
	EnvironmentUID string
	CellID         string
	PlacementEpoch int64
	Revision       int64
	Kind           DeliveryCommandKind
	SnapshotDigest string
	State          DeliveryCommandState
	Attempts       int
	LastError      string
}

// ClaimedDeliveryCommand is a command a cell's agent holds under a claim.
type ClaimedDeliveryCommand struct {
	DeliveryCommand
	OperationID    string
	OperationKind  DeliveryOperationKind
	ClaimID        string
	ClaimExpiresAt time.Time
	Snapshot       []byte
}

// DeliveryClaim names the claim an agent acts under.
type DeliveryClaim struct {
	CellID    string
	CommandID string
	ClaimID   string
}

// DeliveryAck is an agent's reply after it took a claimed command (and wrote it, for an
// apply) and read back the release and the record.
type DeliveryAck struct {
	Claim DeliveryClaim
	// ResourceUID, Generation and SnapshotDigest are what the agent read back from the
	// cell's EnvironmentRelease after it took the claim.
	ResourceUID    string
	Generation     int64
	SnapshotDigest string
	// RecordUID is the UID of the environment's EnvironmentStatusRecord, read back after
	// the claim too. The acknowledgement binds the pair.
	RecordUID string
}

// DeliveryRetirement is the cell's confirmation that it carried out a retire command: the
// epoch its EnvironmentRegistration records as deleted up to, read after the cleanup of
// section 6.4 ended (the namespaces gone and their absence proved).
type DeliveryRetirement struct {
	Claim       DeliveryClaim
	DeletedUpTo int64
}

// DeliveryStatus is one observation of an environment's EnvironmentRelease in a cell.
type DeliveryStatus struct {
	CellID         string
	EnvironmentUID string
	ResourceUID    string
	// RecordUID is the cell's durable record of the environment the sequence was reserved
	// in. Seq never restarts under one record, not even when the resource is recreated; a
	// new record starts again at 1, under another UID.
	RecordUID          string
	Seq                int64
	PlacementEpoch     int64
	Revision           int64
	Generation         int64
	ObservedGeneration int64
	Ready              bool
	SnapshotDigest     string
}

// DeliveryCellState is what a cell acknowledged of an environment and last reported.
type DeliveryCellState struct {
	EnvironmentUID string
	CellID         string
	BoundUID       string
	BoundRecordUID string
	// BindingGeneration counts the bindings of the environment in the cell; accepted
	// statuses are ordered by (BindingGeneration, AcceptedSeq).
	BindingGeneration int64
	AckedEpoch        int64
	AckedRevision     int64
	AcceptedSeq       int64
	// Status is the last accepted status, nil before the first one and after a rebinding.
	Status *DeliveryStatus
}
