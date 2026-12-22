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
