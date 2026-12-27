// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The delivery deadline, before the cell's acknowledgement (#1481;
// formal/delivery/CellDeadlines.tla DeliveryCount and FailDelivery). The cell's reports
// count it (delivery_observe_cell); this file reads it and maps the failure's answers.

// maxDeliveryBudget is the bound the database takes for a budget.
const maxDeliveryBudget = 24 * time.Hour

func (s DeliveryDeadlineSettings) delivery() time.Duration {
	if s.Delivery > 0 {
		return s.Delivery
	}
	return DefaultDeliveryBudget
}

// readDeliveryDeadline fills out.Delivery with the delivery deadline of the environment's
// operation in flight, on the request pool, scoped to tenant.
func (o *PostgresDeliveryOutbox) readDeliveryDeadline(ctx context.Context, tenant string, envUID pgtype.UUID, out *ports.DeliveryDeadlines) error {
	d := &out.Delivery
	d.Budget = o.Deadlines.delivery()
	row, err := generated.New().DeliveryAcknowledgementDeadline(ctx, db.Generated(o.DB), generated.DeliveryAcknowledgementDeadlineParams{
		TenantID: tenant, EnvironmentUid: envUID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delivery outbox: delivery deadline of environment %s: %w", out.EnvironmentUID, err)
	}
	if pgtypeUUIDToString(row.InflightOperationID) == "" || !row.Counted {
		return nil
	}
	d.Consumed = time.Duration(row.ConsumedUs) * time.Microsecond
	d.LastCountedReportSeq = row.CountedSeq
	d.Decidable = row.Decidable
	d.Expired = d.Decidable && d.Consumed >= d.Budget
	return nil
}

// FailOnDeliveryDeadline ends the operation as failed when its delivery deadline is spent,
// on the worker pool, across tenants. The failure is a terminal transition, so it runs and
// is repeated as InDeliveryWorkerTransaction says.
func (o *PostgresDeliveryOutbox) FailOnDeliveryDeadline(ctx context.Context, environmentUID, operationID string) (ports.DeliveryDecision, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	opID, err := parseDeliveryUUID("operation", operationID)
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	what := fmt.Sprintf("delivery deadline of operation %s of environment %s", operationID, environmentUID)
	budget := o.Deadlines.delivery()
	if budget > maxDeliveryBudget {
		return ports.DeliveryDecision{}, fmt.Errorf("delivery outbox: %s: budget %s above %s: %w", what, budget,
			maxDeliveryBudget, ports.ErrDeliveryInvalidRequest)
	}
	pool, err := o.ownPool("fail on the delivery deadline")
	if err != nil {
		return ports.DeliveryDecision{}, err
	}
	row, err := InDeliveryWorkerTransaction(ctx, pool, func(tx pgx.Tx) (generated.FailDeliveryOnDeliveryDeadlineRow, error) {
		return generated.New().FailDeliveryOnDeliveryDeadline(ctx, tx, generated.FailDeliveryOnDeliveryDeadlineParams{
			EnvironmentUid: envUID, OperationID: opID, BudgetSeconds: budget.Seconds(),
		})
	})
	if err != nil {
		return ports.DeliveryDecision{}, deliveryError(what, err)
	}
	return decisionOf(what, row.Outcome, pgtypeUUIDToString(row.OperationID), row.Revision, row.Reason)
}
