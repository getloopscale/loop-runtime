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
	"github.com/getloopscale/loop-runtime/api/internal/db/dbconv"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresDeliveryOutbox stores delivery revisions and the commands that carry them to the
// cells (migration 000092, #1094). RegisterEnvironment and CommandsOf run on the request
// pool under the caller's tenant; RecordRevision runs in the caller's transaction; Claim,
// Defer and Fail run on the cross-tenant worker pool that serves the cells' agents, bound
// to the cell the agent authenticated as.
//
// Every method takes the time it acts at. Time decides only when a claim may be taken
// again and when a deferred command is due; it never confirms a delivery.
type PostgresDeliveryOutbox struct {
	DB db.DBTX
}

var hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

var deliveryOperationKinds = map[ports.DeliveryOperationKind]bool{
	ports.DeliveryOperationDeploy: true, ports.DeliveryOperationRollback: true,
	ports.DeliveryOperationPromote: true, ports.DeliveryOperationScale: true,
	ports.DeliveryOperationDomain: true, ports.DeliveryOperationPause: true,
	ports.DeliveryOperationResume: true, ports.DeliveryOperationRemoveApp: true,
	ports.DeliveryOperationCompensation: true, ports.DeliveryOperationMove: true,
	ports.DeliveryOperationDelete: true, ports.DeliveryOperationRunDefinition: true,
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
// commit together, or none of them does. The environment's row is locked until tx ends, so
// revisions of one environment are numbered one after the other. The new command supersedes
// the environment's pending command for the same cell. A request whose operation ID already
// recorded a revision gets that revision back, with no new command, when its digest matches,
// and ErrDeliveryOperationConflict when it does not.
func (o *PostgresDeliveryOutbox) RecordRevision(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryRevisionRequest, now time.Time) (ports.DeliveryRevision, error) {
	if tx == nil {
		return ports.DeliveryRevision{}, errors.New("delivery outbox: record a revision: a transaction is required")
	}
	envUID, opID, err := validateRevisionRequest(in)
	if err != nil {
		return ports.DeliveryRevision{}, err
	}
	q, g := generated.New(), tx.GeneratedDB()
	if _, err := q.LockDeliveryEnvironment(ctx, g, generated.LockDeliveryEnvironmentParams{
		TenantID: in.TenantID, EnvironmentUid: envUID,
	}); err != nil {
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
		if existing.RequestDigest != in.RequestDigest || existing.OperationKind != string(in.OperationKind) {
			return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: operation %s of environment %s recorded revision %d: %w",
				in.OperationID, in.EnvironmentUID, existing.Revision, ports.ErrDeliveryOperationConflict)
		}
		r := deliveryRevisionFromRow(existing)
		r.Replayed = true
		return r, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: look up operation %s: %w", in.OperationID, err)
	}

	env, err := q.AdvanceDeliveryRevision(ctx, g, generated.AdvanceDeliveryRevisionParams{TenantID: in.TenantID, EnvironmentUid: envUID})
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
	at := dbconv.TimeToTimestamptz(now)
	if _, err := q.SupersedeDeliveryCommands(ctx, g, generated.SupersedeDeliveryCommandsParams{
		Now: at, TenantID: in.TenantID, EnvironmentUid: envUID, CellID: env.CellID,
		PlacementEpoch: env.PlacementEpoch, Revision: env.LastRevision,
	}); err != nil {
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: supersede the commands before revision %d: %w", env.LastRevision, err)
	}
	if _, err := q.InsertDeliveryCommand(ctx, g, generated.InsertDeliveryCommandParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, CellID: env.CellID,
		PlacementEpoch: env.PlacementEpoch, Revision: env.LastRevision,
		Kind: string(ports.DeliveryCommandApply), SnapshotDigest: digest, Now: at,
	}); err != nil {
		return ports.DeliveryRevision{}, fmt.Errorf("delivery outbox: queue revision %d for cell %s: %w", env.LastRevision, env.CellID, err)
	}
	return deliveryRevisionFromRow(rev), nil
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
// a new claim that lasts lease from now. A command another transaction holds is skipped.
func (o *PostgresDeliveryOutbox) Claim(ctx context.Context, cellID string, now time.Time, lease time.Duration, batch int32) ([]ports.ClaimedDeliveryCommand, error) {
	if cellID == "" || lease <= 0 || batch <= 0 {
		return nil, fmt.Errorf("delivery outbox: claim needs a cell, a positive lease and a positive batch (cell %q, lease %s, batch %d)", cellID, lease, batch)
	}
	rows, err := generated.New().ClaimDeliveryCommands(ctx, db.Generated(o.DB), generated.ClaimDeliveryCommandsParams{
		Now: dbconv.TimeToTimestamptz(now), LeaseSeconds: lease.Seconds(), CellID: cellID, Batch: batch,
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
			ClaimID: pgtypeUUIDToString(r.ClaimID), ClaimExpiresAt: r.ClaimExpiresAt.Time,
			Snapshot: r.Snapshot,
		})
	}
	return out, nil
}

// Defer gives a claimed command back, to be taken again at retryAt, and records why. Only
// the current claim may defer; any other gets ErrDeliveryClaimNotCurrent and changes
// nothing.
func (o *PostgresDeliveryOutbox) Defer(ctx context.Context, claim ports.DeliveryClaim, now, retryAt time.Time, reason string) error {
	id, claimID, err := parseClaim(claim)
	if err != nil {
		return err
	}
	n, err := generated.New().DeferDeliveryCommand(ctx, db.Generated(o.DB), generated.DeferDeliveryCommandParams{
		RetryAt: dbconv.TimeToTimestamptz(retryAt), LastError: reason, Now: dbconv.TimeToTimestamptz(now),
		ID: id, CellID: claim.CellID, ClaimID: claimID,
	})
	if err != nil {
		return fmt.Errorf("delivery outbox: defer command %s: %w", claim.CommandID, err)
	}
	if n == 0 {
		return fmt.Errorf("delivery outbox: defer command %s under claim %s: %w", claim.CommandID, claim.ClaimID, ports.ErrDeliveryClaimNotCurrent)
	}
	return nil
}

// Fail ends a claimed command with an error no retry can fix. Only the current claim may
// fail it; any other gets ErrDeliveryClaimNotCurrent and changes nothing.
func (o *PostgresDeliveryOutbox) Fail(ctx context.Context, claim ports.DeliveryClaim, now time.Time, reason string) error {
	id, claimID, err := parseClaim(claim)
	if err != nil {
		return err
	}
	n, err := generated.New().FailDeliveryCommand(ctx, db.Generated(o.DB), generated.FailDeliveryCommandParams{
		LastError: reason, Now: dbconv.TimeToTimestamptz(now), ID: id, CellID: claim.CellID, ClaimID: claimID,
	})
	if err != nil {
		return fmt.Errorf("delivery outbox: fail command %s: %w", claim.CommandID, err)
	}
	if n == 0 {
		return fmt.Errorf("delivery outbox: fail command %s under claim %s: %w", claim.CommandID, claim.ClaimID, ports.ErrDeliveryClaimNotCurrent)
	}
	return nil
}

// SnapshotDigest is the hex SHA-256 of a snapshot, as the outbox records it.
func SnapshotDigest(snapshot []byte) string {
	sum := sha256.Sum256(snapshot)
	return hex.EncodeToString(sum[:])
}

func validateRevisionRequest(in ports.DeliveryRevisionRequest) (pgtype.UUID, pgtype.UUID, error) {
	envUID, err := parseDeliveryUUID("environment", in.EnvironmentUID)
	if err != nil {
		return envUID, pgtype.UUID{}, err
	}
	opID, err := parseDeliveryUUID("operation", in.OperationID)
	if err != nil {
		return envUID, opID, err
	}
	switch {
	case in.TenantID == "":
		return envUID, opID, errors.New("delivery outbox: record a revision: the tenant is empty")
	case !deliveryOperationKinds[in.OperationKind]:
		return envUID, opID, fmt.Errorf("delivery outbox: record a revision: unknown operation kind %q", in.OperationKind)
	case !hexDigest.MatchString(in.RequestDigest):
		return envUID, opID, fmt.Errorf("delivery outbox: record a revision: request digest %q is not a hex SHA-256", in.RequestDigest)
	case len(in.Snapshot) == 0:
		return envUID, opID, errors.New("delivery outbox: record a revision: the snapshot is empty")
	}
	return envUID, opID, nil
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
