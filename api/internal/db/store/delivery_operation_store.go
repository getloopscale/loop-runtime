// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"encoding/json"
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

// validateOperationRequest checks what delivery_begin_operation checks, before the
// database, and parses the request's UUIDs.
func validateOperationRequest(what string, in ports.DeliveryOperationRequest) (env, op, source pgtype.UUID, err error) {
	env, op, err = validateRevisionRequest(in.DeliveryRevisionRequest)
	if err != nil {
		return env, op, source, err
	}
	if !beginnable[in.OperationKind] {
		return env, op, source, fmt.Errorf("delivery outbox: %s of kind %q: %w", what, in.OperationKind, ports.ErrDeliveryOperationNotSupported)
	}
	source, err = validateReleaseRequest(what, in)
	return env, op, source, err
}

// validateReleaseRequest checks the release, source and correlation of a deploy, rollback
// or promote, and parses the source.
func validateReleaseRequest(what string, in ports.DeliveryOperationRequest) (source pgtype.UUID, err error) {
	switch {
	case in.ReleaseID == "" || len(in.ReleaseID) > 128:
		return source, fmt.Errorf("delivery outbox: %s: release ID %q is empty or above 128 bytes: %w", what, in.ReleaseID, ports.ErrDeliveryInvalidRequest)
	case (in.OperationKind == ports.DeliveryOperationPromote) != (in.SourceEnvironmentUID != ""):
		return source, fmt.Errorf("delivery outbox: %s: a promote names its source environment and no other kind does: %w", what, ports.ErrDeliveryInvalidRequest)
	case in.SourceEnvironmentUID != "" && in.SourceEnvironmentUID == in.EnvironmentUID:
		return source, fmt.Errorf("delivery outbox: %s: a promote takes its release from another environment: %w", what, ports.ErrDeliveryInvalidRequest)
	case len(in.Configuration) != 0:
		return source, fmt.Errorf("delivery outbox: %s: a %s carries no configuration: %w", what, in.OperationKind, ports.ErrDeliveryInvalidRequest)
	}
	if err := validateCorrelation(what, in.CorrelationID); err != nil {
		return source, err
	}
	if in.SourceEnvironmentUID != "" {
		if source, err = parseDeliveryUUID("source environment", in.SourceEnvironmentUID); err != nil {
			return source, err
		}
	}
	return source, textTheDatabaseHolds("release ID", in.ReleaseID)
}

func validateCorrelation(what, correlationID string) error {
	if len(correlationID) > 128 {
		return fmt.Errorf("delivery outbox: %s: the correlation ID is above 128 bytes: %w", what, ports.ErrDeliveryInvalidRequest)
	}
	return textTheDatabaseHolds("correlation ID", correlationID)
}

// maxConfigurationBytes is the bound delivery_operations holds a configuration to.
const maxConfigurationBytes = 65536

// validateRequest checks what delivery_request_operation checks, before the database, and
// parses the request's UUIDs. A request the decision worker would have to render, a change
// of configuration or a deploy with no snapshot, is refused while no renderer is wired
// (ErrDeliveryRenderNotWired).
func (o *PostgresDeliveryOutbox) validateRequest(what string, in ports.DeliveryOperationRequest) (env, op, source pgtype.UUID, err error) {
	if env, err = parseDeliveryUUID("environment", in.EnvironmentUID); err != nil {
		return env, op, source, err
	}
	if op, err = parseDeliveryUUID("operation", in.OperationID); err != nil {
		return env, op, source, err
	}
	switch {
	case in.TenantID == "":
		return env, op, source, fmt.Errorf("delivery outbox: %s: the tenant is empty: %w", what, ports.ErrDeliveryInvalidRequest)
	case !hexDigest.MatchString(in.RequestDigest):
		return env, op, source, fmt.Errorf("delivery outbox: %s: request digest %q is not a hex SHA-256: %w", what, in.RequestDigest, ports.ErrDeliveryInvalidRequest)
	case in.ConfigurationVersion < 0:
		return env, op, source, fmt.Errorf("delivery outbox: %s: configuration version %d is negative: %w", what, in.ConfigurationVersion, ports.ErrDeliveryInvalidRequest)
	}
	if ports.DeliveryConfigurationKinds[in.OperationKind] {
		switch {
		case in.ReleaseID != "" || in.SourceEnvironmentUID != "" || len(in.Snapshot) != 0 || in.ConfigurationVersion != 0:
			return env, op, source, fmt.Errorf("delivery outbox: %s: a %s change carries its configuration alone, no release, source, snapshot or version: %w", what, in.OperationKind, ports.ErrDeliveryInvalidRequest)
		case len(in.Configuration) > maxConfigurationBytes:
			return env, op, source, fmt.Errorf("delivery outbox: %s: the configuration is above %d bytes: %w", what, maxConfigurationBytes, ports.ErrDeliveryInvalidRequest)
		case !isJSONObject(in.Configuration):
			return env, op, source, fmt.Errorf("delivery outbox: %s: the configuration is not a non-empty JSON object: %w", what, ports.ErrDeliveryInvalidRequest)
		}
		if err := ports.CheckOperationConfiguration(in.OperationKind, in.Configuration); err != nil {
			return env, op, source, fmt.Errorf("delivery outbox: %s: %w", what, err)
		}
		if !o.RendersStartingOperations {
			return env, op, source, fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryRenderNotWired)
		}
		return env, op, source, validateCorrelation(what, in.CorrelationID)
	}
	if in.OperationKind == ports.DeliveryOperationRemoveApp {
		// The removal of the last app carries the empty snapshot it was rendered with at
		// request time: nothing renders it later (migration delivery_remove_app).
		if len(in.Snapshot) == 0 {
			return env, op, source, fmt.Errorf("delivery outbox: %s: a remove_app carries its empty snapshot: %w", what, ports.ErrDeliveryInvalidRequest)
		}
		source, err = validateReleaseRequest(what, in)
		return env, op, source, err
	}
	if !beginnable[in.OperationKind] {
		return env, op, source, fmt.Errorf("delivery outbox: %s of kind %q: %w", what, in.OperationKind, ports.ErrDeliveryOperationNotSupported)
	}
	if len(in.Snapshot) == 0 && !o.RendersStartingOperations {
		return env, op, source, fmt.Errorf("delivery outbox: %s: a %s with no snapshot: %w", what, in.OperationKind, ports.ErrDeliveryRenderNotWired)
	}
	source, err = validateReleaseRequest(what, in)
	return env, op, source, err
}

// isJSONObject reports whether raw is a JSON object with at least one member.
func isJSONObject(raw json.RawMessage) bool {
	var v map[string]json.RawMessage
	return json.Unmarshal(raw, &v) == nil && v != nil && len(v) > 0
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

// RequestOperation asks for the operation in tx (migrations delivery_pending_operations and delivery_configuration_operations): it starts at
// once when the environment runs nothing (in flight, or starting for the decision worker to
// render), and waits for its turn otherwise, as the pending set's carrier or folded into a
// set. The same operation ID asking the same thing again answers where it stands
// (DeliveryRequestReplayed); the same ID with another kind, digest, release, source or
// configuration is ErrDeliveryOperationConflict. The environment's row is locked until tx
// ends.
func (o *PostgresDeliveryOutbox) RequestOperation(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error) {
	if tx == nil {
		return ports.DeliveryRequestAnswer{}, errors.New("delivery outbox: request an operation: a transaction is required")
	}
	what := fmt.Sprintf("request %s %s of environment %s", in.OperationKind, in.OperationID, in.EnvironmentUID)
	envUID, opID, source, err := o.validateRequest(what, in)
	if err != nil {
		return ports.DeliveryRequestAnswer{}, err
	}
	params := generated.RequestDeliveryOperationParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, OperationID: opID,
		OperationKind: string(in.OperationKind), RequestDigest: in.RequestDigest,
		SourceEnvironmentUid: source, CorrelationID: in.CorrelationID, Configuration: []byte(in.Configuration),
	}
	if in.ReleaseID != "" {
		params.ReleaseID = &in.ReleaseID
	}
	if len(in.Snapshot) != 0 {
		// An empty snapshot is none: the operation is rendered when it starts.
		params.Snapshot = in.Snapshot
		params.ConfigurationVersion = &in.ConfigurationVersion
	}
	row, err := generated.New().RequestDeliveryOperation(ctx, tx.GeneratedDB(), params)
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
	superseded := make([]string, 0, len(row.SupersededOperationIds))
	for _, id := range row.SupersededOperationIds {
		superseded = append(superseded, pgtypeUUIDToString(id))
	}
	return ports.DeliveryRequestAnswer{
		Outcome: outcome, State: state, Revision: row.Revision, SupersededOperationIDs: superseded,
	}, nil
}

// operationStates are the states of delivery_operations.
var operationStates = map[string]ports.DeliveryOperationState{
	"pending": ports.DeliveryOperationPending, "starting": ports.DeliveryOperationStarting,
	"in_flight":  ports.DeliveryOperationInFlight,
	"succeeded":  ports.DeliveryOperationState(ports.DeliveryTransitionSucceeded),
	"failed":     ports.DeliveryOperationState(ports.DeliveryTransitionFailed),
	"cancelled":  ports.DeliveryOperationState(ports.DeliveryTransitionCancelled),
	"superseded": ports.DeliveryOperationState(ports.DeliveryTransitionSuperseded),
}

// ConfigurationVersion reads, in tx under the tenant's scope, the environment's configuration
// version: a caller that renders a deploy, rollback or promote before it asks for it reads
// the version first and asks with it (DeliveryOperationRequest.ConfigurationVersion).
func (o *PostgresDeliveryOutbox) ConfigurationVersion(ctx context.Context, tx *db.PgxTxAdapter, tenantID, environmentUID string) (int64, error) {
	if tx == nil {
		return 0, errors.New("delivery outbox: configuration version: a transaction is required")
	}
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return 0, err
	}
	v, err := generated.New().DeliveryConfigurationVersion(ctx, tx.GeneratedDB(), generated.DeliveryConfigurationVersionParams{
		TenantID: tenantID, EnvironmentUid: envUID,
	})
	if err != nil {
		return 0, deliveryError("configuration version of environment "+environmentUID, err)
	}
	return v, nil
}

// PauseState reads, on q under the tenant's scope, the pause of an environment registered for
// delivery from its pause and resume operations (ports.DeliveryPauseState), and whether the
// operation operationID is already recorded. A request reads it in the transaction that asks
// for its operation, under the environment's lock, so no other pause or resume of the
// environment is asked for between the read and the request.
func (o *PostgresDeliveryOutbox) PauseState(ctx context.Context, q db.DBTX, tenantID, environmentUID, operationID string) (ports.DeliveryPauseState, error) {
	if q == nil {
		return ports.DeliveryPauseState{}, errors.New("delivery outbox: read the pause of an environment: a connection is required")
	}
	if tenantID == "" {
		return ports.DeliveryPauseState{}, fmt.Errorf("delivery outbox: read the pause of environment %s: the tenant is empty: %w", environmentUID, ports.ErrDeliveryInvalidRequest)
	}
	env, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryPauseState{}, err
	}
	op, err := parseDeliveryUUID("operation", operationID)
	if err != nil {
		return ports.DeliveryPauseState{}, err
	}
	row, err := generated.New().DeliveryPauseState(ctx, db.Generated(q), generated.DeliveryPauseStateParams{
		TenantID: tenantID, EnvironmentUid: env, OperationID: op,
	})
	if err != nil {
		return ports.DeliveryPauseState{}, deliveryError("read the pause of environment "+environmentUID, err)
	}
	return ports.DeliveryPauseState{
		Requested: row.Requested, Effective: row.Effective, OperationRecorded: row.OperationRecorded,
	}, nil
}
