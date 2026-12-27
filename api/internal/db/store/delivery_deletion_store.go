// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// RecordDeletion records the deletion of an environment in every cell that may hold it
// (migration delivery_environment_deletion, delivery_record_deletion; formal/delivery/DeliveryProtocol.tla Delete).
// It runs on the worker pool, as one statement the database commits. In it every operation
// that has not ended, pending, starting or in flight, ends as cancelled (ENVIRONMENT_DELETED)
// with its terminal event, the deletion
// takes the environment's next revision, every pending command is superseded, and each cell
// that had a command of the environment, and the environment's cell, gets a retire command.
// The environment then records no other operation or revision (ErrDeliveryEnvironmentDeleting).
//
// An environment has one deletion: asked for again, under the same operation or another,
// it returns the recorded one, Completed once every cell confirmed it.
func (o *PostgresDeliveryOutbox) RecordDeletion(ctx context.Context, in ports.DeliveryDeletionRequest) (ports.DeliveryDeletion, error) {
	if in.TenantID == "" {
		return ports.DeliveryDeletion{}, fmt.Errorf("delivery outbox: record a deletion: the tenant is empty: %w", ports.ErrDeliveryInvalidRequest)
	}
	if !hexDigest.MatchString(in.RequestDigest) {
		return ports.DeliveryDeletion{}, fmt.Errorf("delivery outbox: record a deletion: request digest %q is not a hex SHA-256: %w", in.RequestDigest, ports.ErrDeliveryInvalidRequest)
	}
	if err := textTheDatabaseHolds("tenant", in.TenantID); err != nil {
		return ports.DeliveryDeletion{}, err
	}
	envUID, err := parseDeliveryUUID("environment", in.EnvironmentUID)
	if err != nil {
		return ports.DeliveryDeletion{}, err
	}
	opID, err := parseDeliveryUUID("operation", in.OperationID)
	if err != nil {
		return ports.DeliveryDeletion{}, err
	}
	pool, err := o.ownPool("record a deletion")
	if err != nil {
		return ports.DeliveryDeletion{}, err
	}
	row, err := generated.New().RecordDeliveryDeletion(ctx, pool, generated.RecordDeliveryDeletionParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, OperationID: opID, RequestDigest: in.RequestDigest,
	})
	if err != nil {
		return ports.DeliveryDeletion{}, deliveryError(fmt.Sprintf("record the deletion %s of environment %s", in.OperationID, in.EnvironmentUID), err)
	}
	return ports.DeliveryDeletion{
		EnvironmentUID: pgtypeUUIDToString(row.EnvironmentUid), OperationID: pgtypeUUIDToString(row.OperationID),
		Revision: row.Revision, PlacementEpoch: row.PlacementEpoch, Replayed: row.Replayed, Completed: row.Completed,
	}, nil
}

// ConfirmRetirement records that the cell removed what it held of the environment of a
// claimed retire command (migration delivery_environment_deletion, delivery_confirm_retirement;
// DeliveryProtocol.tla ConfirmDeleted). It runs on the worker pool, as one statement. The
// claim must be the current, unexpired claim of a pending retire command of the cell
// (ErrDeliveryClaimNotCurrent); an apply is acknowledged with what the agent read back,
// never here (ErrDeliveryOperationNotSupported). The same confirmation sent again after a
// lost response is recognised by its claim and succeeds without changing anything.
//
// The cell's deletion ends only on a command at its key or newer. The last cell to confirm
// marks the environment deleted, clears its active revision and writes environment.deleted,
// once.
func (o *PostgresDeliveryOutbox) ConfirmRetirement(ctx context.Context, claim ports.DeliveryClaim) error {
	id, claimID, err := parseClaim(claim)
	if err != nil {
		return err
	}
	pool, err := o.ownPool("confirm a retirement")
	if err != nil {
		return err
	}
	what := fmt.Sprintf("confirm the retirement %s of cell %s under claim %s", claim.CommandID, claim.CellID, claim.ClaimID)
	outcome, err := generated.New().ConfirmDeliveryRetirement(ctx, pool, generated.ConfirmDeliveryRetirementParams{
		CellID: claim.CellID, ID: id, ClaimID: claimID,
	})
	if err != nil {
		return deliveryError(what, err)
	}
	switch outcome {
	case "acknowledged", "replayed":
		return nil
	case "not_current":
		return fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryClaimNotCurrent)
	case "not_retire":
		return fmt.Errorf("delivery outbox: %s: an apply is acknowledged with its read-back: %w", what, ports.ErrDeliveryOperationNotSupported)
	}
	return fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
}

// DeletionCells returns the deletion of the environment in each cell, in the order of the
// cells' IDs: empty when no deletion is recorded.
func (o *PostgresDeliveryOutbox) DeletionCells(ctx context.Context, tenantID, environmentUID string) ([]ports.DeliveryDeletionCell, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return nil, err
	}
	rows, err := generated.New().DeliveryDeletionCells(ctx, db.Generated(o.DB), generated.DeliveryDeletionCellsParams{
		TenantID: tenantID, EnvironmentUid: envUID,
	})
	if err != nil {
		return nil, fmt.Errorf("delivery outbox: list the deletion of environment %s by cell: %w", environmentUID, err)
	}
	out := make([]ports.DeliveryDeletionCell, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.DeliveryDeletionCell{
			CellID: r.CellID, PlacementEpoch: r.PlacementEpoch, Revision: r.Revision, Confirmed: r.ConfirmedAt.Valid,
		})
	}
	return out, nil
}
