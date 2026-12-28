// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresDeliveryRepair is the delivery repair sweep's store (migration 000135), on the
// worker pool.
type PostgresDeliveryRepair struct {
	DB *db.PgxAdapter
}

// RepairCandidates lists, across tenants, the environments a pass of the sweep looks at,
// in UUID order after after ("" for the first), at most limit.
func (r *PostgresDeliveryRepair) RepairCandidates(ctx context.Context, after string, limit int) ([]string, error) {
	// The nil UUID names no environment, so the first page starts after it.
	from := pgtype.UUID{Valid: true}
	if after != "" {
		var err error
		if from, err = parseDeliveryUUID("environment", after); err != nil {
			return nil, err
		}
	}
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("delivery repair: candidates: a limit of %d is not 1 to 1000: %w", limit, ports.ErrDeliveryInvalidRequest)
	}
	rows, err := generated.New().DeliveryRepairCandidates(ctx, db.Generated(r.DB), generated.DeliveryRepairCandidatesParams{
		After: from, Batch: int32(limit), //nolint:gosec // bounded above
	})
	if err != nil {
		return nil, deliveryError("repair candidates", err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, pgtypeUUIDToString(row))
	}
	return out, nil
}

// Repair repairs one environment in a transaction of its own under READ COMMITTED, with
// the worker's retry on a serialization failure or a deadlock.
func (r *PostgresDeliveryRepair) Repair(ctx context.Context, environmentUID string) (ports.DeliveryRepair, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryRepair{}, err
	}
	what := fmt.Sprintf("repair of environment %s", environmentUID)
	if r.DB == nil || r.DB.Pool == nil {
		return ports.DeliveryRepair{}, fmt.Errorf("delivery outbox: %s: the repair needs the worker pool itself", what)
	}
	row, err := InDeliveryWorkerTransaction(ctx, r.DB.Pool, func(tx pgx.Tx) (generated.RepairDeliveryEnvironmentRow, error) {
		return generated.New().RepairDeliveryEnvironment(ctx, tx, envUID)
	})
	if err != nil {
		return ports.DeliveryRepair{}, deliveryError(what, err)
	}
	out := ports.DeliveryRepair{
		Outcome: ports.DeliveryRepairOutcome(row.Outcome), Reason: row.Reason,
		PlacementEpoch: row.PlacementEpoch, Revision: row.Revision,
	}
	switch out.Outcome {
	case ports.DeliveryRepairRedelivered, ports.DeliveryRepairNeedsNewRevision,
		ports.DeliveryRepairNeedsCompensation, ports.DeliveryRepairNothing:
		return out, nil
	}
	return ports.DeliveryRepair{}, fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, row.Outcome)
}
