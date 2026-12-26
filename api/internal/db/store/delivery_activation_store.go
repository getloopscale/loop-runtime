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
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// What a delivery deploy's activation does besides ending its operation (#1664). The
// decision that activates a deploy also points the environment target at its release,
// writes deploy.live and deploy.completed to the build's event stream and records the
// activation's effects (metrics and the release activated callback), all in the decision's
// transaction, through a DeliveryActivationAnnouncer. A consumer runs the effects later,
// from delivery_activation_effects.

// DeliveredDeploy is a delivery deploy the decision just activated, read in the decision's
// transaction: its release is ACTIVE.
type DeliveredDeploy struct {
	EnvironmentUID string
	OperationID    string
	Release        *db.Release
}

// DeliveryActivationAnnouncer writes, in tx, the transaction of the decision that activated
// deploy, what the activation tells the rest of the platform. An error rolls the decision
// back with it.
type DeliveryActivationAnnouncer interface {
	AnnounceDeliveryActivation(ctx context.Context, tx db.DBTX, deploy DeliveredDeploy) error
}

// announceActivation hands the deploy the decision activated in tx to the announcer. An
// operation of another kind than deploy moves no release, and has nothing to announce.
func (o *PostgresDeliveryOutbox) announceActivation(ctx context.Context, tx pgx.Tx, environmentUID pgtype.UUID, operationID pgtype.UUID) error {
	row, err := generated.New().DeliveredDeployRelease(ctx, tx, generated.DeliveredDeployReleaseParams{
		EnvironmentUid: environmentUID, OperationID: operationID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the release of the deploy it activated: %w", err)
	}
	deploy := DeliveredDeploy{
		EnvironmentUID: pgtypeUUIDToString(environmentUID), OperationID: pgtypeUUIDToString(operationID),
		Release: generatedRowToRelease(row),
	}
	if err := o.Announcer.AnnounceDeliveryActivation(ctx, &db.PgxTxAdapter{Tx: tx}, deploy); err != nil {
		return fmt.Errorf("announce the activation of deploy %s: %w", deploy.OperationID, err)
	}
	return nil
}

// SetDelivered points the environment target at the release a delivery deploy activated,
// in tx, the decision's transaction: the release is both the one asked for and the one that
// runs. A newer deploy that waits behind it is a pending operation of the environment, which
// the target does not show. A target it creates for a preview environment is of kind
// preview, as the GitOps path's SetPreviewDesired makes it, so the plan's environment count
// leaves it out.
func (s *PostgresEnvironmentTargetStore) SetDelivered(ctx context.Context, tx db.DBTX, tenantID, projectID, env, releaseID, updatedBy, correlationID string) error {
	if tx == nil {
		return errors.New("environment target store: set delivered: the decision's transaction is required")
	}
	kind := "permanent"
	if naming.IsPreviewEnv(env) {
		kind = "preview"
	}
	if err := generated.New().SetDeliveredEnvironmentTarget(ctx, db.Generated(tx), generated.SetDeliveredEnvironmentTargetParams{
		TenantID: tenantID, ProjectID: projectID, Environment: env, Kind: kind, ReleaseID: releaseID,
		UpdatedBy: updatedBy, CorrelationID: correlationID,
	}); err != nil {
		return fmt.Errorf("environment target store: set delivered: %w", err)
	}
	return nil
}

// DeliveryActivationEffect is one activation of a delivery deploy whose effects outside the
// database have not run.
type DeliveryActivationEffect struct {
	EnvironmentUID   string
	OperationID      string
	TenantID         string
	ProjectID        string
	Environment      string
	ReleaseID        string
	BuildID          string
	DurationSeconds  int
	ReleaseCreatedAt time.Time
	// ActivatedAt is when the decision recorded the activation, by the database's clock.
	ActivatedAt time.Time
}

// PostgresDeliveryActivationEffects is the queue of delivery_activation_effects, on the
// worker pool: Record in the decision's transaction, Consume on the background loops.
type PostgresDeliveryActivationEffects struct {
	DB *db.PgxAdapter
}

// Record queues the effects of an activation in tx, the decision's transaction.
func (s *PostgresDeliveryActivationEffects) Record(ctx context.Context, tx db.DBTX, e DeliveryActivationEffect) error {
	if tx == nil {
		return errors.New("delivery activation effects: record: the decision's transaction is required")
	}
	envUID, err := parseDeliveryUUID("environment", e.EnvironmentUID)
	if err != nil {
		return err
	}
	opID, err := parseDeliveryUUID("operation", e.OperationID)
	if err != nil {
		return err
	}
	if e.DurationSeconds < 0 || e.DurationSeconds > maxEffectSeconds {
		return fmt.Errorf("delivery activation effects: record: a duration of %d s is not 0 to %d", e.DurationSeconds, maxEffectSeconds)
	}
	if err := generated.New().RecordDeliveryActivationEffects(ctx, db.Generated(tx), generated.RecordDeliveryActivationEffectsParams{
		EnvironmentUid: envUID, OperationID: opID, TenantID: e.TenantID, ProjectID: e.ProjectID,
		Environment: e.Environment, ReleaseID: e.ReleaseID, BuildID: e.BuildID,
		DurationSeconds:  int32(e.DurationSeconds), //nolint:gosec // bounded above
		ReleaseCreatedAt: pgtype.Timestamptz{Time: e.ReleaseCreatedAt, Valid: true},
	}); err != nil {
		return deliveryError("record the effects of the activation of operation "+e.OperationID, err)
	}
	return nil
}

// maxEffectSeconds bounds a recorded duration to what the column holds.
const maxEffectSeconds = 1<<31 - 1

// Consume takes up to batch activations whose effects have not run, oldest first and
// skipping any another consumer holds, runs run on each in that order, and deletes them, in
// one transaction. It returns how many it took. An activation whose transaction fails after
// run ran on it stays, and the next Consume runs it again: run is at least once.
func (s *PostgresDeliveryActivationEffects) Consume(ctx context.Context, batch int, run func(DeliveryActivationEffect)) (int, error) {
	if s.DB == nil || s.DB.Pool == nil {
		return 0, errors.New("delivery activation effects: consume runs only on the worker pool")
	}
	if batch < 1 || batch > 1000 {
		return 0, fmt.Errorf("delivery activation effects: consume: a batch of %d is not 1 to 1000", batch)
	}
	tx, err := s.DB.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("delivery activation effects: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit
	q := generated.New()
	rows, err := q.TakeDeliveryActivationEffects(ctx, tx, int32(batch)) //nolint:gosec // bounded above
	if err != nil {
		return 0, fmt.Errorf("delivery activation effects: take: %w", err)
	}
	for _, r := range rows {
		run(DeliveryActivationEffect{
			EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid), OperationID: pgtypeUUIDToString(r.OperationID),
			TenantID: r.TenantID, ProjectID: r.ProjectID, Environment: r.Environment, ReleaseID: r.ReleaseID,
			BuildID: r.BuildID, DurationSeconds: int(r.DurationSeconds),
			ReleaseCreatedAt: r.ReleaseCreatedAt.Time, ActivatedAt: r.ActivatedAt.Time,
		})
		n, err := q.DeleteDeliveryActivationEffects(ctx, tx, generated.DeleteDeliveryActivationEffectsParams{
			EnvironmentUid: r.EnvironmentUid, OperationID: r.OperationID,
		})
		if err != nil {
			return 0, fmt.Errorf("delivery activation effects: delete operation %s: %w", pgtypeUUIDToString(r.OperationID), err)
		}
		if n != 1 {
			return 0, fmt.Errorf("delivery activation effects: delete operation %s removed %d rows, want the one it took", pgtypeUUIDToString(r.OperationID), n)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("delivery activation effects: commit: %w", err)
	}
	return len(rows), nil
}
