// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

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
// CANCELLED_BY_USER or, when the environment's deletion ends it, ENVIRONMENT_DELETED, a
// supersession SUPERSEDED, and a success none. The schema holds the same sets
// (delivery_reason_code_fits, migrations 000106 and delivery_environment_deletion).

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
	// Configuration is what a change of configuration (scale, pause, resume, domain) asks
	// for, a JSON object the outbox records and never reads; empty for every other kind.
	Configuration json.RawMessage
	// ConfigurationVersion is the environment's configuration version, as the outbox's
	// ConfigurationVersion read it before the render, that the Snapshot of a deploy, rollback or promote was rendered with: the snapshot is used
	// only while the environment's version is still it. 0 is the version of an environment
	// that never had a change of configuration. A deploy with no Snapshot, and a change of
	// configuration, are rendered when they start.
	ConfigurationVersion int64
}

// DeliveryConfigurationKinds are the kinds that carry a configuration and no release.
var DeliveryConfigurationKinds = map[DeliveryOperationKind]bool{
	DeliveryOperationScale: true, DeliveryOperationPause: true, DeliveryOperationResume: true, DeliveryOperationDomain: true,
}

// DeliveryOperationState is where an operation stands: pending, in flight, or the
// transition it ended in.
type DeliveryOperationState string

const (
	// DeliveryOperationPending: the operation waits for the one in flight to end; it holds
	// no revision yet.
	DeliveryOperationPending DeliveryOperationState = "pending"
	// DeliveryOperationStarting: the operation is the environment's next one and holds no
	// revision yet; the decision worker renders it (delivery_render_operation, delivery_configuration_operations).
	DeliveryOperationStarting DeliveryOperationState = "starting"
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
	// SupersededOperationIDs are the operations superseded by this one so far, in the order
	// they ended: the one that waited in its place, a change of its kind in its set, or a
	// change of its kind handed on to its set. A replay answers them as they stand then.
	SupersededOperationIDs []string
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
	// ErrDeliveryConfigurationChanged is returned for a direct start in an environment that
	// had a change of configuration, which the start's snapshot cannot carry.
	ErrDeliveryConfigurationChanged = errors.New("the environment's configuration changed; request the operation instead")
	// ErrDeliveryRenderNotWired is returned for a request that needs the decision worker to
	// render it (a change of configuration, or a deploy with no snapshot) while no
	// DeliveryRenderer is wired.
	ErrDeliveryRenderNotWired = errors.New("no delivery renderer is wired to render the operation when it starts")
)

// The render of a starting operation (migration delivery_configuration_operations). The decision worker reads what to
// render, renders the snapshot with a DeliveryRenderer and records it under the
// environment's lock.

// DeliveryConfigurationChange is one change of configuration a render carries.
type DeliveryConfigurationChange struct {
	Kind          DeliveryOperationKind
	OperationID   string
	Configuration json.RawMessage
}

// DeliveryRenderInput is what the environment's starting operation renders.
type DeliveryRenderInput struct {
	TenantID       string
	EnvironmentUID string
	OperationID    string
	OperationKind  DeliveryOperationKind
	// ReleaseID is the release to render: the operation's own, or, for a set of changes, the
	// release the environment serves; empty when it serves none.
	ReleaseID string
	// Changes is the database's map of the changes carried, kind to operation ID; the
	// render is recorded with it, and refused when it moved meanwhile.
	Changes json.RawMessage
	// Configurations are the carried changes, in the order they were asked for: a renderer
	// applies them in that order.
	Configurations []DeliveryConfigurationChange
	StartingAt     time.Time
	// StartedFor is how long the operation has been starting, by the database's clock.
	StartedFor time.Duration
}

// DeliveryRenderOutcome is what recording a render did.
type DeliveryRenderOutcome string

const (
	// DeliveryRenderRendered: the revision and its command are recorded.
	DeliveryRenderRendered DeliveryRenderOutcome = "rendered"
	// DeliveryRenderReplayed: the operation is in flight with this render already.
	DeliveryRenderReplayed DeliveryRenderOutcome = "replayed"
	// DeliveryRenderChanged: the operation's changes moved since they were read.
	DeliveryRenderChanged DeliveryRenderOutcome = "changed"
	// DeliveryRenderNotStarting: the operation is not the one starting any more.
	DeliveryRenderNotStarting DeliveryRenderOutcome = "not_starting"
	// DeliveryRenderFailed: the operation ended with MANIFEST_RENDER_FAILED.
	DeliveryRenderFailed DeliveryRenderOutcome = "failed"
)

// DeliveryRenderer renders the snapshot of a starting operation. An error wrapping
// ErrDeliveryRenderRefused is final: the operation fails with MANIFEST_RENDER_FAILED. Any
// other error is retried on the worker's next pass, up to its render deadline.
type DeliveryRenderer interface {
	Render(ctx context.Context, in DeliveryRenderInput) ([]byte, error)
}

// ErrDeliveryRenderRefused marks a render that no later attempt can make.
var ErrDeliveryRenderRefused = errors.New("the operation cannot be rendered")

// EndedDeliveryRollback is a rollback through the outbox whose record closed with its
// operation's end (migration 000123), claimed once to be counted.
type EndedDeliveryRollback struct {
	TenantID    string
	Environment string
	// Succeeded is whether the record closed SUCCEEDED: the target is ACTIVE.
	Succeeded bool
}
