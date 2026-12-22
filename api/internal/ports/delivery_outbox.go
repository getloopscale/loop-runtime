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
// until its terminal decision settles it; only its compensation may start before. A
// cell's agent claims a pending command under a lease, and only the current claim may
// give the command back or fail it.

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
	// has no terminal decision yet and the request is not its compensation.
	ErrDeliveryOperationInFlight = errors.New("another operation of the environment is in flight")
	// ErrDeliveryOperationNotInFlight is returned when the operation to settle or
	// compensate is not the one in flight.
	ErrDeliveryOperationNotInFlight = errors.New("the operation is not the one in flight")
	// ErrDeliveryOperationNotSupported is returned for an operation kind the outbox does not
	// carry yet: deletion and moves need their own commands.
	ErrDeliveryOperationNotSupported = errors.New("the outbox does not carry this operation kind yet")
	// ErrDeliveryClaimNotCurrent is returned when a claim is not the current, unexpired
	// claim of a pending command of the cell: it expired, another claim replaced it, a
	// newer revision superseded the command, or the command belongs to another cell.
	ErrDeliveryClaimNotCurrent = errors.New("the claim is not the current claim of a pending command of this cell")
	// ErrDeliveryDigestDiverged is returned when the agent read back other manifests than
	// the command's under its key. The command is blocked.
	ErrDeliveryDigestDiverged = errors.New("the cell holds other manifests under the command's key")
	// ErrDeliveryUIDNotBound is returned when an acknowledgement names a resource UID other
	// than the one bound for the environment in the cell, without showing the bound one gone.
	ErrDeliveryUIDNotBound = errors.New("the resource UID is not the one bound for the environment in the cell")
	// ErrDeliveryUIDRetired is returned when an acknowledgement would bind a UID that an
	// earlier rebinding replaced.
	ErrDeliveryUIDRetired = errors.New("the resource UID was replaced and is retired")
	// ErrDeliveryStatusStale is returned for a status that is not from the bound resource,
	// or whose sequence is not above the last one accepted. Nothing changes.
	ErrDeliveryStatusStale = errors.New("the status is not from the bound resource or not newer than the last one accepted")
	// ErrDeliveryStatusAheadOfAck is returned for a status of a key, or an epoch, the cell
	// has not acknowledged. The agent keeps it and reports it again after the
	// acknowledgement.
	ErrDeliveryStatusAheadOfAck = errors.New("the status is for a key the cell has not acknowledged")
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
	// Compensates names the operation in flight this compensation replaces. Set only, and
	// always, for DeliveryOperationCompensation.
	Compensates string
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

// DeliveryAck is an agent's reply after writing a claimed command and reading it back.
type DeliveryAck struct {
	Claim DeliveryClaim
	// ResourceUID, Generation and SnapshotDigest are what the agent read back from the
	// cell's EnvironmentRelease after the write.
	ResourceUID    string
	Generation     int64
	SnapshotDigest string
	// ReplacesUID is set when the agent found the bound resource gone and created another:
	// it names the bound UID, which is retired for good.
	ReplacesUID string
}

// DeliveryStatus is one observation of an environment's EnvironmentRelease in a cell.
type DeliveryStatus struct {
	CellID         string
	EnvironmentUID string
	ResourceUID    string
	// Seq comes from the cell's durable record of the environment: it never restarts, not
	// even when the resource is recreated.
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
	AckedEpoch     int64
	AckedRevision  int64
	AcceptedSeq    int64
	// Status is the last accepted status, nil before the first one and after a rebinding.
	Status *DeliveryStatus
}
