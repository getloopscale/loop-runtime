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

// validateOperationRequest checks what delivery_begin_operation and
// delivery_request_operation check, before the database, and parses the request's UUIDs.
func validateOperationRequest(what string, in ports.DeliveryOperationRequest) (env, op, source pgtype.UUID, err error) {
	env, op, err = validateRevisionRequest(in.DeliveryRevisionRequest)
	if err != nil {
		return env, op, source, err
	}
	switch {
	case !beginnable[in.OperationKind]:
		return env, op, source, fmt.Errorf("delivery outbox: %s of kind %q: %w", what, in.OperationKind, ports.ErrDeliveryOperationNotSupported)
	case in.ReleaseID == "" || len(in.ReleaseID) > 128:
		return env, op, source, fmt.Errorf("delivery outbox: %s: release ID %q is empty or above 128 bytes: %w", what, in.ReleaseID, ports.ErrDeliveryInvalidRequest)
	case (in.OperationKind == ports.DeliveryOperationPromote) != (in.SourceEnvironmentUID != ""):
		return env, op, source, fmt.Errorf("delivery outbox: %s: a promote names its source environment and no other kind does: %w", what, ports.ErrDeliveryInvalidRequest)
	case in.SourceEnvironmentUID != "" && in.SourceEnvironmentUID == in.EnvironmentUID:
		return env, op, source, fmt.Errorf("delivery outbox: %s: a promote takes its release from another environment: %w", what, ports.ErrDeliveryInvalidRequest)
	case len(in.CorrelationID) > 128:
		return env, op, source, fmt.Errorf("delivery outbox: %s: the correlation ID is above 128 bytes: %w", what, ports.ErrDeliveryInvalidRequest)
	}
	if in.SourceEnvironmentUID != "" {
		if source, err = parseDeliveryUUID("source environment", in.SourceEnvironmentUID); err != nil {
			return env, op, source, err
		}
	}
	for field, v := range map[string]string{"release ID": in.ReleaseID, "correlation ID": in.CorrelationID} {
		if err := textTheDatabaseHolds(field, v); err != nil {
			return env, op, source, err
		}
	}
	return env, op, source, nil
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
	envUID, opID, source, err := validateOperationRequest("begin an operation", in)
	if err != nil {
		return ports.DeliveryRevision{}, err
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

// requestOutcomes are the outcomes delivery_request_operation answers.
var requestOutcomes = map[string]ports.DeliveryRequestOutcome{
	"started": ports.DeliveryRequestStarted, "pending": ports.DeliveryRequestPending, "replayed": ports.DeliveryRequestReplayed,
}

// RequestOperation asks for the operation in tx (migration 000113): it starts at once when
// the environment runs nothing, and waits for its turn otherwise, superseding the one that
// waited. The same operation ID asking the same thing again answers where it stands
// (DeliveryRequestReplayed); the same ID with another kind, digest, release or source is
// ErrDeliveryOperationConflict. The environment's row is locked until tx ends.
func (o *PostgresDeliveryOutbox) RequestOperation(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error) {
	if tx == nil {
		return ports.DeliveryRequestAnswer{}, errors.New("delivery outbox: request an operation: a transaction is required")
	}
	envUID, opID, source, err := validateOperationRequest("request an operation", in)
	if err != nil {
		return ports.DeliveryRequestAnswer{}, err
	}
	what := fmt.Sprintf("request %s %s of environment %s", in.OperationKind, in.OperationID, in.EnvironmentUID)
	row, err := generated.New().RequestDeliveryOperation(ctx, tx.GeneratedDB(), generated.RequestDeliveryOperationParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, OperationID: opID,
		OperationKind: string(in.OperationKind), RequestDigest: in.RequestDigest, Snapshot: in.Snapshot,
		ReleaseID: in.ReleaseID, SourceEnvironmentUid: source, CorrelationID: in.CorrelationID,
	})
	if err != nil {
		return ports.DeliveryRequestAnswer{}, deliveryError(what, err)
	}
	outcome, ok := requestOutcomes[row.Outcome]
	if !ok {
		return ports.DeliveryRequestAnswer{}, fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, row.Outcome)
	}
	state, ok := operationStates[row.State]
	if !ok {
		return ports.DeliveryRequestAnswer{}, fmt.Errorf("delivery outbox: %s: unknown state %q", what, row.State)
	}
	return ports.DeliveryRequestAnswer{
		Outcome: outcome, State: state, Revision: row.Revision,
		SupersededOperationID: pgtypeUUIDToString(row.SupersededOperationID),
	}, nil
}

// operationStates are the states of delivery_operations.
var operationStates = map[string]ports.DeliveryOperationState{
	"pending": ports.DeliveryOperationPending, "in_flight": ports.DeliveryOperationInFlight,
	"succeeded":  ports.DeliveryOperationState(ports.DeliveryTransitionSucceeded),
	"failed":     ports.DeliveryOperationState(ports.DeliveryTransitionFailed),
	"cancelled":  ports.DeliveryOperationState(ports.DeliveryTransitionCancelled),
	"superseded": ports.DeliveryOperationState(ports.DeliveryTransitionSuperseded),
}
