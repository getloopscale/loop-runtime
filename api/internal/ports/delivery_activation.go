// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"context"
	"time"
)

// The decision that ends a delivery operation (#1094, plan sections 4.4, 4.5 and 4.7;
// formal/delivery/ActivationDecision.tla). A deploy answers 202 with its revision; an
// activator, a worker with a lease, then asks the cell for a certification and takes the
// decision. Nothing waits for a cell inside a request. The API and the CLI read the result
// from the environment's status and from the operation's terminal event.
//
// One SQL function takes the decision, so activation and cancellation are two outcomes of
// one conditional step and never both win. It locks the environment's row
// (delivery_environments, FOR NO KEY UPDATE) before any other row, in the order
// delivery_finish_operation and delivery_record_revision use. In the same transaction it
// records the operation's terminal through delivery_finish_operation (phase 6a), with the
// DeliveryOperationTerminal below. That terminal is the only event of the operation's end
// (deploy.succeeded, rollback.succeeded or deploy.cancelled); the decision emits no event
// of its own for it.

// DeliveryDecisionOutcome is what the decision answered.
type DeliveryDecisionOutcome string

const (
	// DeliveryDecisionActivated: the revision is ACTIVE and the operation ended.
	DeliveryDecisionActivated DeliveryDecisionOutcome = "activated"
	// DeliveryDecisionCancelled: the operation ended by cancellation; nothing was activated.
	DeliveryDecisionCancelled DeliveryDecisionOutcome = "cancelled"
	// DeliveryDecisionExpired: the certification request outlived its validity; ask again.
	DeliveryDecisionExpired DeliveryDecisionOutcome = "expired"
	// DeliveryDecisionSuperseded: the request is of an earlier intent or observation
	// session; ask again.
	DeliveryDecisionSuperseded DeliveryDecisionOutcome = "superseded"
	// DeliveryDecisionNotReady: the latest accepted status leaves a required component out,
	// or it was accepted before the request; wait for a newer status.
	DeliveryDecisionNotReady DeliveryDecisionOutcome = "not_ready"
	// DeliveryDecisionNegative: the latest accepted status reports a required component
	// that is not Ready.
	DeliveryDecisionNegative DeliveryDecisionOutcome = "negative"
	// DeliveryDecisionObservationUnavailable: the cell's observation is down or not yet
	// complete, so no decision is taken about its environments.
	DeliveryDecisionObservationUnavailable DeliveryDecisionOutcome = "observation_unavailable"
	// DeliveryDecisionStale: the operation already ended; this call changed nothing.
	DeliveryDecisionStale DeliveryDecisionOutcome = "stale"
)

// Terminal reports whether the outcome ended the operation.
func (o DeliveryDecisionOutcome) Terminal() bool {
	return o == DeliveryDecisionActivated || o == DeliveryDecisionCancelled
}

// DeliveryCertificationRequest is one request for a certification of the environment's
// revision. Its validity runs from IssuedAt by the database's clock.
type DeliveryCertificationRequest struct {
	ID             string
	EnvironmentUID string
	OperationID    string
	Revision       int64
	IssuedAt       time.Time
	ValidUntil     time.Time
}

// DeliveryDecision is the answer of one decision.
type DeliveryDecision struct {
	Outcome     DeliveryDecisionOutcome
	OperationID string
	Revision    int64
	// Reason says, for an outcome that is not terminal, which condition failed (the
	// component that is not Ready, the session that replaced the request's).
	Reason string
}

// DeliveryActivator takes the decisions of the delivery path.
type DeliveryActivator interface {
	// RequestCertification issues a request for the environment's operation in flight.
	RequestCertification(ctx context.Context, environmentUID string) (DeliveryCertificationRequest, error)
	// Activate decides on a request: activated, or why not.
	Activate(ctx context.Context, environmentUID, requestID string) (DeliveryDecision, error)
	// Cancel ends the operation by cancellation, unless the decision already went the
	// other way (then DeliveryDecisionStale, with the operation's outcome unchanged).
	Cancel(ctx context.Context, environmentUID, operationID string) (DeliveryDecision, error)
}

// DeliveryOperationTerminal is what the decision hands to delivery_finish_operation, in
// its own transaction, one field per argument of that function. An activation is the
// transition "succeeded" with no reason code; a cancellation is "cancelled" with
// "cancelled_by_user". ExpectedRevision is the revision the decision certified: the
// function refuses the call when the operation is of another one.
type DeliveryOperationTerminal struct {
	TenantID         string
	EnvironmentUID   string
	OperationID      string
	ExpectedRevision int64
	Transition       string
	ReasonCode       string
	Reason           string
}

// EventDeployDegraded is emitted when a status after the activation reports a required
// component that is not Ready. It is not the end of an operation: the environment stays on
// its revision, DEGRADED, and the record of the activation stays.
const EventDeployDegraded = "deploy.degraded"

// CellObservationState is whether the API sees a cell.
type CellObservationState string

const (
	// CellObservationUnknown: no complete, current observation yet (every cell starts so,
	// and returns to it when its observation drops). No terminal decision about its
	// environments, and its deadlines do not run.
	CellObservationUnknown CellObservationState = "unknown"
	// CellObservationAvailable: the API holds a complete, current observation of the cell.
	CellObservationAvailable CellObservationState = "available"
)

// CellObservation is the API's view of one cell. ReportSeq grows with every report the
// cell sends; a deadline counts a slice of time only on a report newer than the last one
// it counted, and only for an environment that report carries in full.
type CellObservation struct {
	CellID    string
	State     CellObservationState
	ReportSeq int64
	Since     time.Time
}

// CellObservations reads the observation of a cell.
type CellObservations interface {
	CellObservation(ctx context.Context, cellID string) (CellObservation, error)
}

// DeliveryDeadline is one deadline of an environment's operation. Consumed counts only
// time under an available observation.
type DeliveryDeadline struct {
	Budget               time.Duration
	Consumed             time.Duration
	LastCountedReportSeq int64
	Expired              bool
}

// DeliveryDeadlines are the three deadlines of an environment's operation in flight:
// delivery (the command acknowledged), progress (the components advancing) and
// observation (a status received).
type DeliveryDeadlines struct {
	EnvironmentUID string
	OperationID    string
	Delivery       DeliveryDeadline
	Progress       DeliveryDeadline
	Observation    DeliveryDeadline
}

// DeliveryDeadlineReader reads the deadlines of an environment's operation in flight.
type DeliveryDeadlineReader interface {
	DeliveryDeadlines(ctx context.Context, environmentUID string) (DeliveryDeadlines, error)
}
