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
	// carry yet: deletion and moves need their own commands, and a compensation needs the
	// content that was ACTIVE before the operation it cancels.
	ErrDeliveryOperationNotSupported = errors.New("the outbox does not carry this operation kind yet")
	// ErrDeliveryEnvironmentRecovering is returned for a revision or a settlement of an
	// environment that left Serving because the database was restored (migration 000104):
	// it decides nothing until recovery compared it with the cell. Sending it again cannot
	// succeed before that.
	ErrDeliveryEnvironmentRecovering = errors.New("the delivery environment is recovering from a database restore")
	// ErrDeliveryClaimNotCurrent is returned when a claim is not the current, unexpired
	// claim of a pending command of the cell: it expired, another claim replaced it, a
	// newer revision superseded the command, or the command belongs to another cell.
	ErrDeliveryClaimNotCurrent = errors.New("the claim is not the current claim of a pending command of this cell")
	// ErrDeliveryDigestDiverged is returned when the agent read back other manifests than
	// the command's under its key. The command is blocked.
	ErrDeliveryDigestDiverged = errors.New("the cell holds other manifests under the command's key")
	// ErrDeliveryUIDRetired is returned when an acknowledgement names a release UID that an
	// earlier acknowledgement replaced. A UID never comes back, so only a cell that lies
	// gets it.
	ErrDeliveryUIDRetired = errors.New("the release UID was replaced and is retired")
	// ErrDeliveryStatusStale is returned for a status the outbox did not take: sent with a
	// version other than the one it holds (an acknowledgement or another status came in
	// between), or not of the acknowledged key and its digest. Nothing changes; the agent
	// gets the version again and reads the release again.
	ErrDeliveryStatusStale = errors.New("the status is not at the current version or not of the acknowledged key")
	// ErrDeliveryInvalidRequest is returned for a claim, acknowledgement or status the
	// outbox refuses before any statement: an ID that is not a canonical UUID, an empty
	// cell or UID, a UID above 128 bytes, a number below its floor, a digest that is not a
	// hex SHA-256 or a negative delay. Sending it again cannot succeed.
	ErrDeliveryInvalidRequest = errors.New("the delivery request is malformed")
	// ErrDeliveryEnvironmentDeleting is returned for a revision of an environment whose
	// deletion is recorded (migration delivery_environment_deletion): nothing is delivered to it after its deletion.
	ErrDeliveryEnvironmentDeleting = errors.New("the delivery environment is being deleted")
	// ErrDeliveryRemovalStale is returned for the removal of an environment's last app
	// rendered from a release that is no longer the environment's ACTIVE one, or before a
	// change of configuration (migration delivery_remove_app). Rendering it again from the
	// environment as it is now can succeed.
	ErrDeliveryRemovalStale = errors.New("the removal was rendered from a release or configuration the environment no longer has")
	// ErrDeliveryWorkerCallNotAlone is returned when the worker calls a delivery function
	// in a transaction that already wrote or locked a row. Each of the worker's calls runs
	// in a transaction of its own (migration 000098), so that no call holds a command or a
	// cell state while it waits for an environment's row.
	ErrDeliveryWorkerCallNotAlone = errors.New("the worker's delivery call does not run in a transaction of its own")
)

// DeliveryEnvironment is an environment as the delivery path names it.
// DeliveryRouteSnapshot is the snapshot of the latest revision of a live environment, read
// for the edge's host-to-cell index.
type DeliveryRouteSnapshot struct {
	TenantID string
	Snapshot []byte
}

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
	// RestoreGeneration is the newest restore generation the database recorded, or 1
	// when it was never restored, read when the claim was taken.
	RestoreGeneration int64
}

// DeliveryClaim names the claim an agent acts under.
type DeliveryClaim struct {
	CellID    string
	CommandID string
	ClaimID   string
}

// DeliveryAck is an agent's reply after it took a claimed apply, wrote it and read back
// the release.
type DeliveryAck struct {
	Claim DeliveryClaim
	// ResourceUID, Generation and SnapshotDigest are what the agent read back from the
	// cell's EnvironmentRelease after it took the claim.
	ResourceUID    string
	Generation     int64
	SnapshotDigest string
}

// DeliveryStatus is one observation of an environment's EnvironmentRelease in a cell.
type DeliveryStatus struct {
	CellID         string
	EnvironmentUID string
	// Version is the status version the agent got before it read the release; the outbox
	// takes the status only at that version, and keeps it with the status it holds. 0, the
	// version before any acknowledgement, is stale.
	Version            int64
	ResourceUID        string
	PlacementEpoch     int64
	Revision           int64
	Generation         int64
	ObservedGeneration int64
	Ready              bool
	SnapshotDigest     string
	// SessionID and ReportSeq name the report of the cell's observation session the status
	// belongs to (CellReport). A status counts toward the environment's progress deadline
	// only in the session's latest report, once. They are the report's, not the content's:
	// the status held is the release at its version, whoever read it (StatusVersion), so
	// CellStates returns them empty.
	SessionID string
	ReportSeq int64
	// Components is the health of each component of the release, as the cell's operator
	// reports it for the release's intent. Activation reads it; a status without it never
	// certifies a revision with required components.
	Components []DeliveryComponent
	// UnavailableReason, when set, says the agent could not observe the environment in this
	// report, and why; the release's fields are then empty. Such a status carries nothing
	// of the environment: it counts toward no deadline and the environment is not
	// decidable until a later report carries it.
	UnavailableReason DeliveryObservationReason
}

// DeliveryComponent is the health of one component of a release.
type DeliveryComponent struct {
	Name       string
	Role       string
	Epoch      int64
	Revision   int64
	Generation int64
	State      string
	Reason     string
}

// DeliveryObservationReason is why the agent could not observe an environment.
type DeliveryObservationReason string

const (
	// DeliveryObservationDuplicateRegistration: the cell holds more than one registration
	// of the environment.
	DeliveryObservationDuplicateRegistration DeliveryObservationReason = "DUPLICATE_REGISTRATION"
	// DeliveryObservationAppNamespaceAmbiguous: the registration names no App namespace, or
	// more than one.
	DeliveryObservationAppNamespaceAmbiguous DeliveryObservationReason = "APP_NAMESPACE_AMBIGUOUS"
	// DeliveryObservationReleaseMissing: the App namespace holds no release of the
	// environment (none, or another environment's).
	DeliveryObservationReleaseMissing DeliveryObservationReason = "RELEASE_MISSING"
	// DeliveryObservationReadFailed: the agent could not read the release.
	DeliveryObservationReadFailed DeliveryObservationReason = "READ_FAILED"
)

// DeliveryCandidate is the epoch and revision of the release a cell holds for an
// environment, whose operation's outcome the cell asks for. Revision 0 names none.
type DeliveryCandidate struct {
	EnvironmentUID string
	PlacementEpoch int64
	Revision       int64
}

// DeliveryCandidateOutcome is how the operation of a cell's candidate stands
// (delivery_candidate_outcomes; formal/delivery/ApplyDesign.tla Requery): one of the
// DeliveryCandidate* outcomes, with the environment's ACTIVE revision beside it, 0 while it
// has none. Only a terminal outcome decides anything in the cell.
type DeliveryCandidateOutcome struct {
	Outcome        string
	ActiveRevision int64
}

// The outcomes of a candidate's operation, as the cell's wire names them.
const (
	DeliveryCandidateNone       = "none"
	DeliveryCandidateInFlight   = "in_flight"
	DeliveryCandidateSucceeded  = "succeeded"
	DeliveryCandidateFailed     = "failed"
	DeliveryCandidateCancelled  = "cancelled"
	DeliveryCandidateSuperseded = "superseded"
)

// DeliveryCellState is what a cell acknowledged of an environment and last reported.
type DeliveryCellState struct {
	EnvironmentUID string
	CellID         string
	// AckedResourceUID is the release UID the last acknowledgement read back.
	AckedResourceUID string
	AckedEpoch       int64
	AckedRevision    int64
	// StatusVersion moves on every acknowledgement and every accepted status.
	StatusVersion int64
	// Status is the last accepted status, of the acknowledged key; nil before the first one
	// and after an acknowledgement.
	Status *DeliveryStatus
}

// CreatedEnvironment is where a new environment was placed: its cell, and its UUID when the
// cell delivers by operator and the environment was registered in the delivery outbox. An
// environment of a GitOps cell has no UUID; one of a tenant without a cell has neither.
type CreatedEnvironment struct {
	UID    string
	CellID string
}

// DeployedApp is an app of a deploy, as its build request names it: its name and its
// services.json type.
type DeployedApp struct {
	Name string
	Type string
}

// DeliveryDeletionRequest asks for the deletion of an environment in every cell that may
// hold it (migration delivery_environment_deletion).
type DeliveryDeletionRequest struct {
	TenantID       string
	EnvironmentUID string
	// OperationID identifies the request: the same ID and digest get the deletion already
	// recorded; the same ID with another digest is refused. Another ID gets the deletion
	// already recorded too: an environment has one deletion.
	OperationID string
	// RequestDigest is the hex SHA-256 of the canonical form of what was asked.
	RequestDigest string
}

// DeliveryDeletion is the recorded deletion of an environment.
type DeliveryDeletion struct {
	EnvironmentUID string
	OperationID    string
	Revision       int64
	PlacementEpoch int64
	// Replayed is true when the deletion was recorded before this request.
	Replayed bool
	// Completed is true once every cell confirmed its retirement: the environment is
	// deleted and environment.deleted was written.
	Completed bool
}

// DeliveryDeletionCell is the deletion of an environment in one cell.
type DeliveryDeletionCell struct {
	CellID         string
	PlacementEpoch int64
	Revision       int64
	// Confirmed is true once the cell confirmed its retirement at this key or a newer one.
	Confirmed bool
}
