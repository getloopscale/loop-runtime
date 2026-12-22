// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresDeliveryOutbox stores delivery revisions and the commands that carry them to the
// cells (migration 000092, #1094). RegisterEnvironment and CommandsOf run on the pool they
// are given; RecordRevision and SettleOperation run in the caller's transaction; Claim,
// Defer and Fail run on the cross-tenant worker pool that serves the cells' agents, bound
// to the cell the agent authenticated as.
//
// Leases are measured on the database's clock, read after any lock is held. Time decides
// only when a claim may be taken again and when a deferred command is due; it never
// confirms a delivery.
type PostgresDeliveryOutbox struct {
	DB db.DBTX
}

var hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// The operation kinds the outbox carries today: each delivers the whole revision to the
// environment's cell. Deletion and moves need retirement commands and a new epoch.
var supportedDeliveryOperations = map[ports.DeliveryOperationKind]bool{
	ports.DeliveryOperationDeploy: true, ports.DeliveryOperationRollback: true,
	ports.DeliveryOperationPromote: true, ports.DeliveryOperationScale: true,
	ports.DeliveryOperationDomain: true, ports.DeliveryOperationPause: true,
	ports.DeliveryOperationResume: true, ports.DeliveryOperationRemoveApp: true,
	ports.DeliveryOperationCompensation: true, ports.DeliveryOperationRunDefinition: true,
}

// RegisterEnvironment gives the environment its UUID, or returns the live environment
// with the same name. cellID places a new environment; a live one keeps its cell.
func (o *PostgresDeliveryOutbox) RegisterEnvironment(ctx context.Context, tenantID, projectID, environment, cellID string) (ports.DeliveryEnvironment, error) {
	row, err := generated.New().RegisterDeliveryEnvironment(ctx, db.Generated(o.DB), generated.RegisterDeliveryEnvironmentParams{
		TenantID: tenantID, ProjectID: projectID, Environment: environment, CellID: cellID,
	})
	if err != nil {
		return ports.DeliveryEnvironment{}, fmt.Errorf("delivery outbox: register environment %s/%s: %w", projectID, environment, err)
	}
	return deliveryEnvironmentFromRow(row), nil
}

// RecordRevision records the next revision of the environment and the command that
// delivers it to the environment's cell, in tx: the revision, its snapshot and its command
// commit together, or none of them does. The environment's row is locked until tx ends.
//
// A request whose operation ID already recorded a revision gets that revision back, with
// no new command, when its kind and digest match, and ErrDeliveryOperationConflict when
// they do not. Otherwise a new operation starts only when no other is in flight
// (ErrDeliveryOperationInFlight); a compensation starts only in place of the operation in
// flight, and never in place of another compensation. The new operation becomes the one in
// flight, and its command supersedes the environment's pending command for the same cell.
func (o *PostgresDeliveryOutbox) RecordRevision(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryRevisionRequest) (ports.DeliveryRevision, error) {
	if tx == nil {
		return ports.DeliveryRevision{}, errors.New("delivery outbox: record a revision: a transaction is required")
	}
	envUID, opID, compensates, err := validateRevisionRequest(in)
	if err != nil {
		return ports.DeliveryRevision{}, err
	}
	q, g := generated.New(), tx.GeneratedDB()
	env, err := q.LockDeliveryEnvironment(ctx, g, generated.LockDeliveryEnvironmentParams{
		TenantID: in.TenantID, EnvironmentUid: envUID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: environment %s: %w", in.EnvironmentUID, ports.ErrDeliveryEnvironmentNotFound)
		}
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: lock environment %s: %w", in.EnvironmentUID, err)
	}

	existing, err := q.DeliveryRevisionByOperation(ctx, g, generated.DeliveryRevisionByOperationParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, OperationID: opID,
	})
	switch {
	case err == nil:
		if existing.RequestDigest != in.RequestDigest {
			return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: operation %s of environment %s recorded revision %d for another request digest: %w",
				in.OperationID, in.EnvironmentUID, existing.Revision, ports.ErrDeliveryOperationConflict)
		}
		if existing.OperationKind != string(in.OperationKind) {
			return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: operation %s of environment %s recorded revision %d as %s, not %s: %w",
				in.OperationID, in.EnvironmentUID, existing.Revision, existing.OperationKind, in.OperationKind, ports.ErrDeliveryOperationConflict)
		}
		r := deliveryRevisionFromRow(existing)
		r.Replayed = true
		return r, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: look up operation %s: %w", in.OperationID, err)
	}

	if err := admitOperation(env, in, compensates); err != nil {
		return ports.DeliveryRevision{}, err
	}
	env, err = q.StartDeliveryOperation(ctx, g, generated.StartDeliveryOperationParams{
		OperationID: opID, OperationKind: string(in.OperationKind), TenantID: in.TenantID, EnvironmentUid: envUID,
	})
	if err != nil {
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: number the revision of environment %s: %w", in.EnvironmentUID, err)
	}
	digest := SnapshotDigest(in.Snapshot)
	rev, err := q.InsertDeliveryRevision(ctx, g, generated.InsertDeliveryRevisionParams{
		EnvironmentUid: envUID, Revision: env.LastRevision, TenantID: in.TenantID,
		PlacementEpoch: env.PlacementEpoch, CellID: env.CellID, OperationID: opID,
		OperationKind: string(in.OperationKind), RequestDigest: in.RequestDigest,
		Snapshot: in.Snapshot, SnapshotDigest: digest,
	})
	if err != nil {
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: record revision %d of environment %s: %w", env.LastRevision, in.EnvironmentUID, err)
	}
	if _, err := q.SupersedeDeliveryCommands(ctx, g, generated.SupersedeDeliveryCommandsParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, CellID: env.CellID,
	}); err != nil {
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: supersede the commands before revision %d: %w", env.LastRevision, err)
	}
	if _, err := q.InsertDeliveryCommand(ctx, g, generated.InsertDeliveryCommandParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, CellID: env.CellID,
		PlacementEpoch: env.PlacementEpoch, Revision: env.LastRevision, RevisionCellID: env.CellID,
		Kind: string(ports.DeliveryCommandApply), SnapshotDigest: digest,
	}); err != nil {
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: queue revision %d for cell %s: %w", env.LastRevision, env.CellID, err)
	}
	return deliveryRevisionFromRow(rev), nil
}

// admitOperation applies the one-operation-in-flight rule (plan section 3.1, B24) to the
// locked environment row; the model's Deploy needs Idle and its CommitCancel needs an
// operation in flight that is not itself a compensation.
func admitOperation(env generated.DeliveryEnvironment, in ports.DeliveryRevisionRequest, compensates pgtype.UUID) error {
	inflight := env.InflightOperationID
	if in.OperationKind != ports.DeliveryOperationCompensation {
		if inflight.Valid {
			return fmt.Errorf("delivery outbox: environment %s runs operation %s: %w",
				in.EnvironmentUID, pgtypeUUIDToString(inflight), ports.ErrDeliveryOperationInFlight)
		}
		return nil
	}
	if !inflight.Valid || inflight.Bytes != compensates.Bytes {
		return fmt.Errorf("delivery outbox: compensate %s in environment %s: %w", in.Compensates, in.EnvironmentUID, ports.ErrDeliveryOperationNotInFlight)
	}
	if env.InflightOperationKind != nil && *env.InflightOperationKind == string(ports.DeliveryOperationCompensation) {
		return fmt.Errorf("delivery outbox: operation %s is a compensation and is not compensated again: %w", in.Compensates, ports.ErrDeliveryOperationInFlight)
	}
	return nil
}

// SettleOperation ends the operation in flight once its terminal decision is recorded in
// tx, so the environment admits the next operation. Settling an operation that is not in
// flight returns ErrDeliveryOperationNotInFlight and changes nothing.
func (o *PostgresDeliveryOutbox) SettleOperation(ctx context.Context, tx *db.PgxTxAdapter, tenantID, environmentUID, operationID string) error {
	if tx == nil {
		return errors.New("delivery outbox: settle an operation: a transaction is required")
	}
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return err
	}
	opID, err := parseDeliveryUUID("operation", operationID)
	if err != nil {
		return err
	}
	n, err := generated.New().SettleDeliveryOperation(ctx, tx.GeneratedDB(), generated.SettleDeliveryOperationParams{
		TenantID: tenantID, EnvironmentUid: envUID, OperationID: opID,
	})
	if err != nil {
		return fmt.Errorf("delivery outbox: settle operation %s: %w", operationID, err)
	}
	if n == 0 {
		return fmt.Errorf("delivery outbox: settle operation %s of environment %s: %w", operationID, environmentUID, ports.ErrDeliveryOperationNotInFlight)
	}
	return nil
}

// CommandsOf returns every command of the environment, oldest key first.
func (o *PostgresDeliveryOutbox) CommandsOf(ctx context.Context, tenantID, environmentUID string) ([]ports.DeliveryCommand, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return nil, err
	}
	rows, err := generated.New().DeliveryCommandsOfEnvironment(ctx, db.Generated(o.DB), generated.DeliveryCommandsOfEnvironmentParams{
		TenantID: tenantID, EnvironmentUid: envUID,
	})
	if err != nil {
		return nil, fmt.Errorf("delivery outbox: list the commands of environment %s: %w", environmentUID, err)
	}
	out := make([]ports.DeliveryCommand, 0, len(rows))
	for _, r := range rows {
		out = append(out, deliveryCommandFromRow(r))
	}
	return out, nil
}

// Claim takes up to batch due commands of the cell that no current claim holds, each under
// a new claim that lasts lease. A command another transaction holds is skipped.
func (o *PostgresDeliveryOutbox) Claim(ctx context.Context, cellID string, lease time.Duration, batch int32) ([]ports.ClaimedDeliveryCommand, error) {
	if err := validateClaimRequest(cellID, lease, batch); err != nil {
		return nil, err
	}
	rows, err := generated.New().ClaimDeliveryCommands(ctx, db.Generated(o.DB), generated.ClaimDeliveryCommandsParams{
		LeaseSeconds: lease.Seconds(), CellID: cellID, Batch: batch,
	})
	if err != nil {
		return nil, fmt.Errorf("delivery outbox: claim the commands of cell %s: %w", cellID, err)
	}
	out := make([]ports.ClaimedDeliveryCommand, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.ClaimedDeliveryCommand{
			DeliveryCommand: ports.DeliveryCommand{
				ID: pgtypeUUIDToString(r.ID), TenantID: r.TenantID,
				EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid), CellID: r.CellID,
				PlacementEpoch: r.PlacementEpoch, Revision: r.Revision,
				Kind: ports.DeliveryCommandKind(r.Kind), SnapshotDigest: r.SnapshotDigest,
				State: ports.DeliveryCommandPending, Attempts: int(r.Attempts),
			},
			OperationID: pgtypeUUIDToString(r.OperationID), OperationKind: ports.DeliveryOperationKind(r.OperationKind),
			ClaimID: pgtypeUUIDToString(r.ClaimID), ClaimExpiresAt: r.ClaimExpiresAt.Time,
			Snapshot: r.Snapshot,
		})
	}
	return out, nil
}

// Defer gives a claimed command back, to be taken again after retryAfter, and records why.
// Only the current, unexpired claim may defer; any other gets ErrDeliveryClaimNotCurrent
// and changes nothing, except that a claim found expired loses its identity for good.
func (o *PostgresDeliveryOutbox) Defer(ctx context.Context, claim ports.DeliveryClaim, retryAfter time.Duration, reason string) error {
	id, claimID, err := parseClaim(claim)
	if err != nil {
		return err
	}
	if retryAfter < 0 {
		return fmt.Errorf("delivery outbox: defer command %s: negative retry delay %s", claim.CommandID, retryAfter)
	}
	return o.underClaim(ctx, "defer", claim, id, claimID, func(g generated.DBTX) (int64, error) {
		return generated.New().DeferDeliveryCommand(ctx, g, generated.DeferDeliveryCommandParams{
			RetrySeconds: retryAfter.Seconds(), LastError: reason, ID: id, ClaimID: claimID,
		})
	})
}

// Fail ends a claimed command with an error no retry can fix. Only the current, unexpired
// claim may fail it; any other gets ErrDeliveryClaimNotCurrent and changes nothing, except
// that a claim found expired loses its identity for good.
func (o *PostgresDeliveryOutbox) Fail(ctx context.Context, claim ports.DeliveryClaim, reason string) error {
	id, claimID, err := parseClaim(claim)
	if err != nil {
		return err
	}
	return o.underClaim(ctx, "fail", claim, id, claimID, func(g generated.DBTX) (int64, error) {
		return generated.New().FailDeliveryCommand(ctx, g, generated.FailDeliveryCommandParams{
			LastError: reason, ID: id, ClaimID: claimID,
		})
	})
}

// underClaim runs act on the claimed command in one transaction: it locks the cell's
// command first, so act reads the claim's expiry on the database's clock with the row
// held. When act changes nothing the claim is not current: expired, replaced, or on a
// command that is no longer pending. It is dropped in the same transaction, so a later
// read of an earlier clock cannot make it current again.
func (o *PostgresDeliveryOutbox) underClaim(ctx context.Context, action string, claim ports.DeliveryClaim, id, claimID pgtype.UUID, act func(generated.DBTX) (int64, error)) error {
	return o.inTx(ctx, action+" command "+claim.CommandID, func(g generated.DBTX) error {
		q := generated.New()
		if _, err := q.LockDeliveryCommandOfCell(ctx, g, generated.LockDeliveryCommandOfCellParams{ID: id, CellID: claim.CellID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("delivery outbox: %s command %s of cell %s: %w", action, claim.CommandID, claim.CellID, ports.ErrDeliveryClaimNotCurrent)
			}
			return fmt.Errorf("delivery outbox: %s command %s: lock it: %w", action, claim.CommandID, err)
		}
		n, err := act(g)
		if err != nil {
			return fmt.Errorf("delivery outbox: %s command %s: %w", action, claim.CommandID, err)
		}
		if n > 0 {
			return nil
		}
		if err := q.DropDeliveryClaim(ctx, g, generated.DropDeliveryClaimParams{
			ID: id, ClaimID: claimID,
		}); err != nil {
			return fmt.Errorf("delivery outbox: %s command %s: drop the expired claim %s: %w", action, claim.CommandID, claim.ClaimID, err)
		}
		return fmt.Errorf("delivery outbox: %s command %s under claim %s: %w", action, claim.CommandID, claim.ClaimID, ports.ErrDeliveryClaimNotCurrent)
	}, ports.ErrDeliveryClaimNotCurrent)
}

// inTx runs fn in a transaction: the caller's when the outbox was given one, a new one on
// the pool otherwise. A new transaction commits when fn succeeds or returns one of the
// errors in keep, whose writes must stand (a dropped claim, a blocked command).
func (o *PostgresDeliveryOutbox) inTx(ctx context.Context, what string, fn func(generated.DBTX) error, keep ...error) error {
	switch d := o.DB.(type) {
	case *db.PgxTxAdapter:
		return fn(d.GeneratedDB())
	case *db.PgxAdapter:
		if d.Pool == nil {
			break
		}
		tx, err := d.Pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("delivery outbox: %s: begin: %w", what, err)
		}
		defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit
		ferr := fn(tx)
		if ferr != nil && !isAnyOf(ferr, keep) {
			return ferr
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("delivery outbox: %s: commit: %w", what, err)
		}
		return ferr
	}
	return fmt.Errorf("delivery outbox: %s needs a pgx pool or transaction, got DBTX %T", what, o.DB)
}

func isAnyOf(err error, targets []error) bool {
	for _, t := range targets {
		if errors.Is(err, t) {
			return true
		}
	}
	return false
}

// SnapshotDigest is the hex SHA-256 of a snapshot, as the outbox records it.
func SnapshotDigest(snapshot []byte) string {
	sum := sha256.Sum256(snapshot)
	return hex.EncodeToString(sum[:])
}

func validateRevisionRequest(in ports.DeliveryRevisionRequest) (envUID, opID, compensates pgtype.UUID, err error) {
	if envUID, err = parseDeliveryUUID("environment", in.EnvironmentUID); err != nil {
		return
	}
	if opID, err = parseDeliveryUUID("operation", in.OperationID); err != nil {
		return
	}
	compensation := in.OperationKind == ports.DeliveryOperationCompensation
	switch {
	case in.TenantID == "":
		err = errors.New("delivery outbox: record a revision: the tenant is empty")
	case !supportedDeliveryOperations[in.OperationKind]:
		err = fmt.Errorf("delivery outbox: record a revision of kind %q: %w", in.OperationKind, ports.ErrDeliveryOperationNotSupported)
	case !hexDigest.MatchString(in.RequestDigest):
		err = fmt.Errorf("delivery outbox: record a revision: request digest %q is not a hex SHA-256", in.RequestDigest)
	case len(in.Snapshot) == 0:
		err = errors.New("delivery outbox: record a revision: the snapshot is empty")
	case compensation:
		compensates, err = parseDeliveryUUID("compensated operation", in.Compensates)
	case in.Compensates != "":
		err = fmt.Errorf("delivery outbox: record a %s: only a compensation names an operation to compensate", in.OperationKind)
	}
	return
}

func validateClaimRequest(cellID string, lease time.Duration, batch int32) error {
	if cellID == "" || lease <= 0 || batch <= 0 {
		return fmt.Errorf("delivery outbox: claim needs a cell, a positive lease and a positive batch (cell %q, lease %s, batch %d)", cellID, lease, batch)
	}
	return nil
}

func parseClaim(c ports.DeliveryClaim) (pgtype.UUID, pgtype.UUID, error) {
	if c.CellID == "" {
		return pgtype.UUID{}, pgtype.UUID{}, errors.New("delivery outbox: the claim names no cell")
	}
	id, err := parseDeliveryUUID("command", c.CommandID)
	if err != nil {
		return id, pgtype.UUID{}, err
	}
	claimID, err := parseDeliveryUUID("claim", c.ClaimID)
	return id, claimID, err
}

func parseDeliveryUUID(what, s string) (pgtype.UUID, error) {
	var u pgtype.UUID
	if err := u.Scan(s); err != nil {
		return u, fmt.Errorf("delivery outbox: %s id %q is not a UUID: %w", what, s, err)
	}
	return u, nil
}

func deliveryEnvironmentFromRow(r generated.DeliveryEnvironment) ports.DeliveryEnvironment {
	return ports.DeliveryEnvironment{
		UID: pgtypeUUIDToString(r.EnvironmentUid), TenantID: r.TenantID, ProjectID: r.ProjectID,
		Environment: r.Environment, CellID: r.CellID, PlacementEpoch: r.PlacementEpoch,
		LastRevision: r.LastRevision,
	}
}

func deliveryRevisionFromRow(r generated.DeliveryRevision) ports.DeliveryRevision {
	return ports.DeliveryRevision{
		EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid), Revision: r.Revision,
		PlacementEpoch: r.PlacementEpoch, CellID: r.CellID, OperationID: pgtypeUUIDToString(r.OperationID),
		OperationKind: ports.DeliveryOperationKind(r.OperationKind), RequestDigest: r.RequestDigest,
		SnapshotDigest: r.SnapshotDigest,
	}
}

func deliveryCommandFromRow(r generated.DeliveryCommand) ports.DeliveryCommand {
	return ports.DeliveryCommand{
		ID: pgtypeUUIDToString(r.ID), TenantID: r.TenantID, EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid),
		CellID: r.CellID, PlacementEpoch: r.PlacementEpoch, Revision: r.Revision,
		Kind: ports.DeliveryCommandKind(r.Kind), SnapshotDigest: r.SnapshotDigest,
		State: ports.DeliveryCommandState(r.State), Attempts: int(r.Attempts), LastError: r.LastError,
	}
}
