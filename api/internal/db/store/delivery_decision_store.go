// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The decision that ends a delivery operation (migration 000107;
// formal/delivery/ActivationDecision.tla). RequestCertification and Activate run on the
// worker pool, across tenants, each alone in a READ COMMITTED transaction of its own that
// is repeated as InDeliveryWorkerTransaction says; Cancel is scoped to the tenant of ctx.
// EnvironmentsToDecide lists the environments the decision worker takes. The rules are the
// database functions'; this file maps their answers.

var _ ports.DeliveryActivator = (*PostgresDeliveryOutbox)(nil)

// certificationValidity is the validity of the requests the outbox issues.
func (s DeliveryDeadlineSettings) certificationValidity() time.Duration {
	if s.CertificationValidity > 0 {
		return s.CertificationValidity
	}
	return ports.DefaultCertificationValidity
}

// RequestCertification issues a certification request for the environment's operation in
// flight, or returns the one still current.
func (o *PostgresDeliveryOutbox) RequestCertification(ctx context.Context, environmentUID string) (ports.DeliveryCertificationRequest, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryCertificationRequest{}, err
	}
	what := "certification request of environment " + environmentUID
	// The request runs in a transaction of its own: a caller's transaction that rolled
	// back would have shown its version for nothing.
	pool, err := o.ownPool("request a certification")
	if err != nil {
		return ports.DeliveryCertificationRequest{}, err
	}
	row, err := InDeliveryWorkerTransaction(ctx, pool, func(tx pgx.Tx) (generated.RequestDeliveryCertificationRow, error) {
		return generated.New().RequestDeliveryCertification(ctx, tx, generated.RequestDeliveryCertificationParams{
			EnvironmentUid: envUID, ValiditySeconds: o.Deadlines.certificationValidity().Seconds(),
		})
	})
	if err != nil {
		return ports.DeliveryCertificationRequest{}, deliveryError(what, err)
	}
	switch row.Outcome {
	case "issued", "current":
		return ports.DeliveryCertificationRequest{
			ID: pgtypeUUIDToString(row.RequestID), EnvironmentUID: environmentUID,
			OperationID: pgtypeUUIDToString(row.OperationID), Revision: row.Revision,
			IssuedAt: row.IssuedAt.Time, ValidUntil: row.ValidUntil.Time, Issued: row.Outcome == "issued",
		}, nil
	case "stale":
		return ports.DeliveryCertificationRequest{}, fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryOperationNotInFlight)
	case "not_acknowledged":
		return ports.DeliveryCertificationRequest{}, fmt.Errorf("delivery outbox: %s: revision %d: %w", what, row.Revision, ports.ErrDeliveryNotAcknowledged)
	case "observation_unavailable":
		return ports.DeliveryCertificationRequest{}, fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryObservationUnavailable)
	}
	return ports.DeliveryCertificationRequest{}, fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, row.Outcome)
}

// decisionOutcomes are the answers of the decision functions.
var decisionOutcomes = map[string]ports.DeliveryDecisionOutcome{}

func init() {
	for _, o := range []ports.DeliveryDecisionOutcome{
		ports.DeliveryDecisionActivated, ports.DeliveryDecisionCancelled, ports.DeliveryDecisionExpired,
		ports.DeliveryDecisionSuperseded, ports.DeliveryDecisionNotReady, ports.DeliveryDecisionNegative,
		ports.DeliveryDecisionObservationUnavailable, ports.DeliveryDecisionStale,
		ports.DeliveryDecisionFailed, ports.DeliveryDecisionWithinDeadline, ports.DeliveryDecisionReady,
	} {
		decisionOutcomes[string(o)] = o
	}
}

func decisionOf(what, outcome, operationID string, revision int64, reason string) (ports.DeliveryDecision, error) {
	o, ok := decisionOutcomes[outcome]
	if !ok {
		return ports.DeliveryDecision{}, fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
	}
	return ports.DeliveryDecision{Outcome: o, OperationID: operationID, Revision: revision, Reason: reason}, nil
}

// Activate decides on the certification request: activated, or why not.
func (o *PostgresDeliveryOutbox) Activate(ctx context.Context, environmentUID, requestID string) (ports.DeliveryDecision, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	reqID, err := parseDeliveryUUID("certification request", requestID)
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	what := fmt.Sprintf("decision on request %s of environment %s", requestID, environmentUID)
	pool, err := o.ownPool("decide")
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	if o.Announcer == nil {
		return ports.DeliveryDecision{}, fmt.Errorf("delivery outbox: %s: no announcer for an activation", what)
	}
	// An activation is announced in the decision's own transaction: the decision and what
	// it tells commit together, or neither does.
	row, err := InDeliveryWorkerTransaction(ctx, pool, func(tx pgx.Tx) (generated.DecideDeliveryRow, error) {
		row, err := generated.New().DecideDelivery(ctx, tx, generated.DecideDeliveryParams{
			EnvironmentUid: envUID, RequestID: reqID,
		})
		if err != nil || row.Outcome != string(ports.DeliveryDecisionActivated) {
			return row, err
		}
		return row, o.announceActivation(ctx, tx, envUID, row.OperationID)
	})
	if err != nil {
		return ports.DeliveryDecision{}, deliveryError(what, err)
	}
	return decisionOf(what, row.Outcome, pgtypeUUIDToString(row.OperationID), row.Revision, row.Reason)
}

// Cancel ends the environment's operation by cancellation, scoped to the tenant of ctx,
// unless it already ended (DeliveryDecisionStale, with how it ended in Reason).
func (o *PostgresDeliveryOutbox) Cancel(ctx context.Context, environmentUID, operationID string) (ports.DeliveryDecision, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	opID, err := parseDeliveryUUID("operation", operationID)
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	what := fmt.Sprintf("cancellation of operation %s of environment %s", operationID, environmentUID)
	tenant, ok := dbtx.TenantScope(ctx)
	if !ok {
		return ports.DeliveryDecision{}, fmt.Errorf("delivery outbox: %s: no tenant in the context: %w", what, ports.ErrDeliveryInvalidRequest)
	}
	row, err := generated.New().CancelDelivery(ctx, db.Generated(o.DB), generated.CancelDeliveryParams{
		TenantID: tenant, EnvironmentUid: envUID, OperationID: opID,
	})
	if err != nil {
		return ports.DeliveryDecision{}, deliveryError(what, err)
	}
	return decisionOf(what, row.Outcome, pgtypeUUIDToString(row.OperationID), row.Revision, row.Reason)
}

// EnvironmentsToDecide lists, across tenants, the serving environments whose operation in
// flight ends by a decision, in UUID order after after ("" for the first), at most limit.
func (o *PostgresDeliveryOutbox) EnvironmentsToDecide(ctx context.Context, after string, limit int) ([]string, error) {
	// The nil UUID names no environment, so the first page starts after it.
	from := pgtype.UUID{Valid: true}
	if after != "" {
		var err error
		if from, err = parseDeliveryUUID("environment", after); err != nil {
			return nil, err
		}
	}
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("delivery outbox: environments to decide: a limit of %d is not 1 to 1000: %w", limit, ports.ErrDeliveryInvalidRequest)
	}
	rows, err := generated.New().DeliveryEnvironmentsToDecide(ctx, db.Generated(o.DB), generated.DeliveryEnvironmentsToDecideParams{
		After: from, Batch: int32(limit), //nolint:gosec // bounded above
	})
	if err != nil {
		return nil, deliveryError("environments to decide", err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, pgtypeUUIDToString(r))
	}
	return out, nil
}

// FailOnProgressDeadline fails the environment's operation in flight when its progress
// deadline ran out, on the worker pool, in a statement the database commits: the
// function counts the time under the environment's locks, so a status the cell sent
// after the caller read the deadline is part of the judgement. It runs as
// InDeliveryWorkerTransaction says.
func (o *PostgresDeliveryOutbox) FailOnProgressDeadline(ctx context.Context, environmentUID, operationID string) (ports.DeliveryDecision, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	opID, err := parseDeliveryUUID("operation", operationID)
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	what := fmt.Sprintf("progress deadline of operation %s of environment %s", operationID, environmentUID)
	pool, err := o.ownPool("fail on the progress deadline")
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	if o.Announcer == nil {
		return ports.DeliveryDecision{}, fmt.Errorf("delivery outbox: %s: no announcer for a failure", what)
	}
	// The failure is a terminal transition, which runs under READ COMMITTED only (000113,
	// LD035), and is repeated on a refusal the database says is transient. It is announced
	// in the same transaction, as an activation is: the failure and its deploy.failed commit
	// together, or neither does.
	row, err := InDeliveryWorkerTransaction(ctx, pool, func(tx pgx.Tx) (generated.FailDeliveryOnProgressDeadlineRow, error) {
		row, err := generated.New().FailDeliveryOnProgressDeadline(ctx, tx, generated.FailDeliveryOnProgressDeadlineParams{
			EnvironmentUid: envUID, OperationID: opID, BudgetSeconds: o.Deadlines.progress().Seconds(),
		})
		if err != nil || row.Outcome != string(ports.DeliveryDecisionFailed) {
			return row, err
		}
		return row, o.announceFailure(ctx, tx, envUID, row.OperationID, row.Reason)
	})
	if err != nil {
		return ports.DeliveryDecision{}, deliveryError(what, err)
	}
	return decisionOf(what, row.Outcome, pgtypeUUIDToString(row.OperationID), row.Revision, row.Reason)
}

// ClaimEndedRollbacks marks, across tenants, at most limit rollbacks through the outbox whose
// record closed and that no claim took yet as counted, and returns them (migration 000123).
func (o *PostgresDeliveryOutbox) ClaimEndedRollbacks(ctx context.Context, limit int) ([]ports.EndedDeliveryRollback, error) {
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("delivery outbox: claim ended rollbacks: a limit of %d is not 1 to 1000: %w", limit, ports.ErrDeliveryInvalidRequest)
	}
	pool, err := o.ownPool("claim ended rollbacks")
	if err != nil {
		return nil, err
	}
	rows, err := InDeliveryWorkerTransaction(ctx, pool, func(tx pgx.Tx) ([]generated.ClaimEndedDeliveryRollbacksRow, error) {
		return generated.New().ClaimEndedDeliveryRollbacks(ctx, tx, int32(limit))
	})
	if err != nil {
		return nil, deliveryError("claim ended rollbacks", err)
	}
	out := make([]ports.EndedDeliveryRollback, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.EndedDeliveryRollback{
			TenantID: r.TenantID, Environment: r.Environment, Succeeded: r.Status == db.RollbackSucceeded,
		})
	}
	return out, nil
}
