// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"context"
	"errors"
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
	// DeliveryDecisionFailed: the operation failed by a deadline that ran out, with the
	// deadline in Reason; nothing was activated.
	DeliveryDecisionFailed DeliveryDecisionOutcome = "failed"
	// DeliveryDecisionWithinDeadline: the deadline asked about is not spent; ask again later.
	DeliveryDecisionWithinDeadline DeliveryDecisionOutcome = "within_deadline"
	// DeliveryDecisionAcknowledged: the cell acknowledged the operation's command, so its
	// delivery deadline is over and the progress deadline runs instead.
	DeliveryDecisionAcknowledged DeliveryDecisionOutcome = "acknowledged"
)

// Terminal reports whether the outcome ended the operation.
func (o DeliveryDecisionOutcome) Terminal() bool {
	return o == DeliveryDecisionActivated || o == DeliveryDecisionCancelled || o == DeliveryDecisionFailed
}

// DeliveryCertificationRequest is one request for a certification of the environment's
// revision. Its validity runs from IssuedAt by the cell's clock in the database. Issued is
// false when the request still current was returned instead of a new one.
type DeliveryCertificationRequest struct {
	ID             string
	EnvironmentUID string
	OperationID    string
	Revision       int64
	IssuedAt       time.Time
	ValidUntil     time.Time
	Issued         bool
}

// DefaultCertificationValidity is how long a certification request stays valid: the
// plan's design hypothesis of 30 seconds (section 4.4), to be measured in phase 5.
const DefaultCertificationValidity = 30 * time.Second

var (
	// ErrDeliveryObservationUnavailable: the environment's cell is not observed now, so no
	// request is issued and no decision is taken about its environments.
	ErrDeliveryObservationUnavailable = errors.New("the environment's cell is not observed")
	// ErrDeliveryCertificationRequestUnknown: the request names no certification request
	// of the environment.
	ErrDeliveryCertificationRequestUnknown = errors.New("the certification request is unknown to the environment")
	// ErrDeliveryNoApplyCommand: the operation's revision has no apply command for its cell,
	// which the outbox records with every revision; the delivery deadline has nothing to
	// count.
	ErrDeliveryNoApplyCommand = errors.New("the operation's revision has no apply command for its cell")
)

// DeliveryDecision is the answer of one decision.
type DeliveryDecision struct {
	Outcome     DeliveryDecisionOutcome
	OperationID string
	// Revision is the operation's revision, or 0 for an operation cancelled while it was
	// pending, which never recorded one (revisions start at 1).
	Revision int64
	// Reason says, for an outcome that is not terminal, which condition failed (the
	// component that is not Ready, the session that replaced the request's).
	Reason string
}

// DeliveryActivator takes the decisions of the delivery path.
type DeliveryActivator interface {
	// RequestCertification issues a request for the environment's operation in flight, or
	// returns the one still current. No operation in flight is
	// ErrDeliveryOperationNotInFlight, a revision the cell has not acknowledged
	// ErrDeliveryNotAcknowledged, and a cell not observed ErrDeliveryObservationUnavailable.
	RequestCertification(ctx context.Context, environmentUID string) (DeliveryCertificationRequest, error)
	// Activate decides on a request: activated, or why not.
	Activate(ctx context.Context, environmentUID, requestID string) (DeliveryDecision, error)
	// Cancel ends the operation by cancellation, unless the decision already went the
	// other way (then DeliveryDecisionStale, with the operation's outcome unchanged).
	Cancel(ctx context.Context, environmentUID, operationID string) (DeliveryDecision, error)
	// FailOnDeliveryDeadline ends the operation as failed (DELIVERY_TIMEOUT) when the cell
	// left its command unacknowledged for the delivery budget of observed time, and takes
	// the command out of delivery. Otherwise it answers why not: within_deadline,
	// acknowledged, observation_unavailable or stale.
	FailOnDeliveryDeadline(ctx context.Context, environmentUID, operationID string) (DeliveryDecision, error)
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

// CellObservationState is whether the API sees a cell (formal/delivery/CellDeadlines.tla,
// avail).
type CellObservationState string

const (
	// CellObservationUnknown: no current observation session, or none with a report
	// within the observation timeout by the database's clock (every cell starts so, and
	// returns to it when its reports stop). No terminal decision about its environments,
	// and their deadlines do not run.
	CellObservationUnknown CellObservationState = "unknown"
	// CellObservationAvailable: the cell's current session reported within the
	// observation timeout. An environment of the cell is decided only once that session
	// also carried its full status (DeliveryDeadline.Decidable).
	CellObservationAvailable CellObservationState = "available"
)

// CellObservation is the API's view of one cell. Session counts the cell's observation
// sessions (a new session ID from the agent opens the next one); ReportSeq is the
// session's latest report, and ReportedAt when the database took it. A deadline counts a
// slice of time only on a report newer than the last one it counted, only for an
// environment that report carries in full, and only within one session.
type CellObservation struct {
	CellID     string
	State      CellObservationState
	Session    int64
	ReportSeq  int64
	ReportedAt time.Time
}

// CellReport opens one report of a cell's observation session: the agent sends it at the
// start of each pass of its reporter, before the pass's statuses (CellDeadlines.tla
// Connect, and the instant a report is taken). SessionID names the agent's session, new
// for every process and every leadership term; ReportSeq grows within it.
type CellReport struct {
	CellID    string
	SessionID string
	ReportSeq int64
}

// CellReportOutcome is what the outbox did with a CellReport.
type CellReportOutcome string

const (
	// CellReportOpened: the report opened the cell's next observation session, because its
	// session ID is new or the cell's previous report is older than the observation
	// timeout. Nothing counted before it gives credit after it.
	CellReportOpened CellReportOutcome = "opened"
	// CellReportTaken: the session's next report.
	CellReportTaken CellReportOutcome = "taken"
	// CellReportUnchanged: the session's latest report again; nothing changed.
	CellReportUnchanged CellReportOutcome = "unchanged"
	// CellReportStale: a report older than the session's latest, or of a session already
	// replaced; nothing changed.
	CellReportStale CellReportOutcome = "stale"
)

// CellObservations reads the observation of a cell.
type CellObservations interface {
	CellObservation(ctx context.Context, cellID string) (CellObservation, error)
}

// DeliveryDeadline is one deadline of an environment's operation. Consumed counts only
// time under an available observation. Decidable holds while the cell is observed and its
// current session carried the environment's full status; Expired is Decidable with
// Consumed at or above Budget, so a deadline never expires about an environment the API
// does not see.
type DeliveryDeadline struct {
	Budget               time.Duration
	Consumed             time.Duration
	LastCountedReportSeq int64
	Decidable            bool
	Expired              bool
}

// DeliveryDeadlines are the three deadlines of an environment's operation in flight:
// delivery (the command acknowledged: the cell's reports from the command on, until the
// acknowledgement), progress (the components
// advancing, from the acknowledgement on) and observation (the cell's reports: Consumed is
// the time since its latest report, and it expires when the cell's observation drops).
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
