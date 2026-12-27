// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import "errors"

// The operations of the delivery path and their terminal transitions (§3.1 of the operator
// plan, #1062). An operation records one revision of an environment through the outbox and
// ends in one terminal transition, which moves the environment's ACTIVE pointer on success,
// writes the operation's terminal event and lets the environment admit its next operation,
// all in one transaction (delivery_finish_operation, migration 000106).

// DeliveryTransition is how an operation ended.
type DeliveryTransition string

const (
	// DeliveryTransitionSucceeded: the revision was certified ready and is ACTIVE.
	DeliveryTransitionSucceeded DeliveryTransition = "succeeded"
	// DeliveryTransitionFailed: the revision will not become ACTIVE; the pointer stays.
	DeliveryTransitionFailed DeliveryTransition = "failed"
	// DeliveryTransitionCancelled: the operation was cancelled before it became ACTIVE.
	DeliveryTransitionCancelled DeliveryTransition = "cancelled"
	// DeliveryTransitionSuperseded: a newer request of the environment replaced an
	// operation that was still waiting for its turn; it never recorded a revision.
	DeliveryTransitionSuperseded DeliveryTransition = "superseded"
)

// DeliveryTransitions are every transition, in the order the schema lists them.
var DeliveryTransitions = []DeliveryTransition{
	DeliveryTransitionSucceeded, DeliveryTransitionFailed, DeliveryTransitionCancelled, DeliveryTransitionSuperseded,
}

// The cause of a terminal transition other than success is its reason_code, one value of
// events.FailureReason: a failure takes one of the failure codes, a cancellation
// CANCELLED_BY_USER, a supersession SUPERSEDED, and a success none. The schema holds the same
// sets (delivery_reason_code_fits, migration 000106).

// DeliveryOperationRequest starts an operation: the revision it records and what the
// operation's terminal event says of it.
type DeliveryOperationRequest struct {
	DeliveryRevisionRequest
	// ReleaseID is the release whose images the revision carries: the new release of a
	// deploy, the earlier release of a rollback, the source's release of a promote.
	ReleaseID string
	// SourceEnvironmentUID is the environment a promote takes its release from; empty for
	// every other kind.
	SourceEnvironmentUID string
	// CorrelationID follows the request into the terminal event; empty when there is none.
	CorrelationID string
}

// DeliveryOperationState is where an operation stands: pending, in flight, or the
// transition it ended in.
type DeliveryOperationState string

const (
	// DeliveryOperationPending: the operation waits for the one in flight to end; it holds
	// no revision yet.
	DeliveryOperationPending DeliveryOperationState = "pending"
	// DeliveryOperationInFlight: the operation's revision is recorded and on its way to the
	// environment's cell.
	DeliveryOperationInFlight DeliveryOperationState = "in_flight"
)

// DeliveryRequestOutcome is what a request for an operation did.
type DeliveryRequestOutcome string

const (
	// DeliveryRequestStarted: the environment ran nothing; the operation is in flight.
	DeliveryRequestStarted DeliveryRequestOutcome = "started"
	// DeliveryRequestPending: the environment runs another operation; this one waits for
	// it, and the one that waited before ended as superseded.
	DeliveryRequestPending DeliveryRequestOutcome = "pending"
	// DeliveryRequestReplayed: the same request was made before; nothing changed.
	DeliveryRequestReplayed DeliveryRequestOutcome = "replayed"
)

// DeliveryRequestAnswer is the answer to a request for an operation.
type DeliveryRequestAnswer struct {
	Outcome DeliveryRequestOutcome
	// State is where the operation stands after the request.
	State DeliveryOperationState
	// Revision is the operation's revision, 0 while it has none (revisions start at 1).
	Revision int64
	// SupersededOperationID is the operation that waited and ended as superseded by this
	// one when it was recorded, empty when none did. A replay answers it too.
	SupersededOperationID string
}

var (
	// ErrDeliveryTerminalConflict is returned when an operation already ended in another
	// transition or with another reason code than the one asked: the decision is recorded
	// and never changes.
	ErrDeliveryTerminalConflict = errors.New("the operation already ended differently")
	// ErrDeliveryNotAcknowledged is returned for a success whose revision the environment's
	// cell has not acknowledged.
	ErrDeliveryNotAcknowledged = errors.New("the cell has not acknowledged the operation's revision")
	// ErrDeliveryOperationEndsByTerminal is returned for a settlement of an operation that
	// ends only through its terminal transition.
	ErrDeliveryOperationEndsByTerminal = errors.New("the operation ends through its terminal transition, not a settlement")
)

// EndedDeliveryRollback is a rollback through the outbox whose record closed with its
// operation's end (migration 000117), claimed once to be counted.
type EndedDeliveryRollback struct {
	TenantID    string
	Environment string
	// Succeeded is whether the record closed SUCCEEDED: the target is ACTIVE.
	Succeeded bool
}
