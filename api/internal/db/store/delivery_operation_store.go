// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The operations of the delivery path (migration 000106). An operation starts here, in the
// caller's transaction, and ends in delivery_finish_operation, which no serving role
// executes: each terminal decision is a database function of its own that holds its rules
// and calls it.

// beginnable are the kinds delivery_begin_operation starts.
var beginnable = map[ports.DeliveryOperationKind]bool{
	ports.DeliveryOperationDeploy: true, ports.DeliveryOperationRollback: true, ports.DeliveryOperationPromote: true,
}

// BeginOperation records the operation's revision, its snapshot, its command and the
// operation in tx, or returns the revision the operation already recorded (Replayed) when
// the same operation ID asks the same thing again. The same ID with another kind, digest,
// release or source is ErrDeliveryOperationConflict; another operation in flight in the
// environment is ErrDeliveryOperationInFlight. The environment's row is locked until tx
// ends.
func (o *PostgresDeliveryOutbox) BeginOperation(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryOperationRequest) (ports.DeliveryRevision, error) {
	if tx == nil {
		return ports.DeliveryRevision{}, errors.New("delivery outbox: begin an operation: a transaction is required")
	}
	envUID, opID, err := validateRevisionRequest(in.DeliveryRevisionRequest)
	if err != nil {
		return ports.DeliveryRevision{}, err
	}
	var source pgtype.UUID
	switch {
	case !beginnable[in.OperationKind]:
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: begin an operation of kind %q: %w", in.OperationKind, ports.ErrDeliveryOperationNotSupported)
	case in.ReleaseID == "" || len(in.ReleaseID) > 128:
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: begin an operation: release ID %q is empty or above 128 bytes: %w", in.ReleaseID, ports.ErrDeliveryInvalidRequest)
	case (in.OperationKind == ports.DeliveryOperationPromote) != (in.SourceEnvironmentUID != ""):
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: begin an operation: a promote names its source environment and no other kind does: %w", ports.ErrDeliveryInvalidRequest)
	case in.SourceEnvironmentUID != "" && in.SourceEnvironmentUID == in.EnvironmentUID:
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: begin an operation: a promote takes its release from another environment: %w", ports.ErrDeliveryInvalidRequest)
	case len(in.CorrelationID) > 128:
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: begin an operation: the correlation ID is above 128 bytes: %w", ports.ErrDeliveryInvalidRequest)
	}
	if in.SourceEnvironmentUID != "" {
		if source, err = parseDeliveryUUID("source environment", in.SourceEnvironmentUID); err != nil {
			return ports.DeliveryRevision{}, err
		}
	}
	for what, v := range map[string]string{"release ID": in.ReleaseID, "correlation ID": in.CorrelationID} {
		if err := textTheDatabaseHolds(what, v); err != nil {
			return ports.DeliveryRevision{}, err
		}
	}
	row, err := generated.New().BeginDeliveryOperation(ctx, tx.GeneratedDB(), generated.BeginDeliveryOperationParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, OperationID: opID,
		OperationKind: string(in.OperationKind), RequestDigest: in.RequestDigest, Snapshot: in.Snapshot,
		ReleaseID: in.ReleaseID, SourceEnvironmentUid: source, CorrelationID: in.CorrelationID,
	})
	if err != nil {
		return ports.DeliveryRevision{}, deliveryError(fmt.Sprintf("begin %s %s of environment %s", in.OperationKind, in.OperationID, in.EnvironmentUID), err)
	}
	return ports.DeliveryRevision{
		EnvironmentUID: pgtypeUUIDToString(row.EnvironmentUid), Revision: row.Revision,
		PlacementEpoch: row.PlacementEpoch, CellID: row.CellID, OperationID: pgtypeUUIDToString(row.OperationID),
		OperationKind: ports.DeliveryOperationKind(row.OperationKind), RequestDigest: row.RequestDigest,
		SnapshotDigest: row.SnapshotDigest, Replayed: row.Replayed,
	}, nil
}
