// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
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

// FailedDeploy is a delivery deploy the decision just failed on its progress deadline, read
// in the decision's transaction: its release is SYNC_FAILED. Reason names what held it back.
type FailedDeploy struct {
	EnvironmentUID string
	OperationID    string
	Release        *db.Release
	Reason         string
}

// DeliveryActivationAnnouncer writes, in tx, the transaction of the decision that ended
// deploy, what the end tells the rest of the platform: an activation, or a failure on the
// progress deadline (#1630). An error rolls the decision back with it.
type DeliveryActivationAnnouncer interface {
	AnnounceDeliveryActivation(ctx context.Context, tx db.DBTX, deploy DeliveredDeploy) error
	// AnnounceDeliveryRollback writes, in tx, what the activation of a rollback tells the
	// rest of the platform: the release it brought back is the environment's.
	AnnounceDeliveryRollback(ctx context.Context, tx db.DBTX, rollback DeliveredRollback) error
	AnnounceDeliveryFailure(ctx context.Context, tx db.DBTX, deploy FailedDeploy) error
}

// DeliveredRollback is a delivery rollback the decision just activated, read in the
// decision's transaction: the release it brought back is ACTIVE. RequestedBy and
// CorrelationID are the rollback's record's.
type DeliveredRollback struct {
	EnvironmentUID string
	OperationID    string
	TenantID       string
	ProjectID      string
	Environment    string
	ReleaseID      string
	RequestedBy    string
	CorrelationID  string
}

// announceActivation hands the deploy or the rollback the decision activated in tx to the
// announcer. A promote, and an operation whose end left its release as it was, have nothing
// to announce.
func (o *PostgresDeliveryOutbox) announceActivation(ctx context.Context, tx pgx.Tx, environmentUID pgtype.UUID, operationID pgtype.UUID) error {
	row, err := generated.New().DeliveredDeployRelease(ctx, tx, generated.DeliveredDeployReleaseParams{
		EnvironmentUid: environmentUID, OperationID: operationID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return o.announceRollback(ctx, tx, environmentUID, operationID)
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

// announceRollback hands the rollback the decision activated in tx to the announcer.
func (o *PostgresDeliveryOutbox) announceRollback(ctx context.Context, tx pgx.Tx, environmentUID pgtype.UUID, operationID pgtype.UUID) error {
	row, err := generated.New().DeliveredRollbackRelease(ctx, tx, generated.DeliveredRollbackReleaseParams{
		EnvironmentUid: environmentUID, OperationID: operationID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the release the rollback it activated brought back: %w", err)
	}
	rollback := DeliveredRollback{
		EnvironmentUID: pgtypeUUIDToString(environmentUID), OperationID: pgtypeUUIDToString(operationID),
		TenantID: row.TenantID, ProjectID: row.ProjectID, Environment: row.Environment, ReleaseID: row.ReleaseID,
		RequestedBy: row.CreatedBy, CorrelationID: row.CorrelationID,
	}
	if err := o.Announcer.AnnounceDeliveryRollback(ctx, &db.PgxTxAdapter{Tx: tx}, rollback); err != nil {
		return fmt.Errorf("announce the activation of rollback %s: %w", rollback.OperationID, err)
	}
	return nil
}

// announceFailure hands the deploy the decision failed in tx to the announcer. An operation
// of another kind than deploy moves no release, and has nothing to announce.
func (o *PostgresDeliveryOutbox) announceFailure(ctx context.Context, tx pgx.Tx, environmentUID pgtype.UUID, operationID pgtype.UUID, reason string) error {
	row, err := generated.New().FailedDeployRelease(ctx, tx, generated.FailedDeployReleaseParams{
		EnvironmentUid: environmentUID, OperationID: operationID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the release of the deploy it failed: %w", err)
	}
	deploy := FailedDeploy{
		EnvironmentUID: pgtypeUUIDToString(environmentUID), OperationID: pgtypeUUIDToString(operationID),
		Release: generatedRowToRelease(row), Reason: reason,
	}
	if err := o.Announcer.AnnounceDeliveryFailure(ctx, &db.PgxTxAdapter{Tx: tx}, deploy); err != nil {
		return fmt.Errorf("announce the failure of deploy %s: %w", deploy.OperationID, err)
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

// Consume claims up to batch activations whose effects have not run and that no consumer
// holds, oldest first, for lease, in a statement of its own. It then runs run on each in that
// order, with no transaction open, and deletes each one after run returns, while the claim
// is still its own. deleted runs after that delete commits, on the activations it removed
// only. It returns how many it claimed, and the errors of the deletes that failed: one that
// fails does not stop the others. An activation whose delete fails, or whose consumer stops
// before it, stays claimed until the lease ends, and the next claim runs it again: run is at
// least once, and deleted at most once (a consumer that stops between the commit and deleted
// skips it). run must return before the lease ends: past it, another consumer may claim the
// activation and run it too.
func (s *PostgresDeliveryActivationEffects) Consume(ctx context.Context, batch int, lease time.Duration, run, deleted func(DeliveryActivationEffect)) (int, error) {
	if s.DB == nil || s.DB.Pool == nil {
		return 0, errors.New("delivery activation effects: consume runs only on the worker pool")
	}
	if batch < 1 || batch > 1000 {
		return 0, fmt.Errorf("delivery activation effects: consume: a batch of %d is not 1 to 1000", batch)
	}
	if lease < time.Second || lease > time.Hour {
		return 0, fmt.Errorf("delivery activation effects: consume: a lease of %s is not 1s to 1h", lease)
	}
	q := generated.New()
	rows, err := q.ClaimDeliveryActivationEffects(ctx, s.DB.Pool, generated.ClaimDeliveryActivationEffectsParams{
		LeaseSeconds: lease.Seconds(), Batch: int32(batch), //nolint:gosec // bounded above
	})
	if err != nil {
		return 0, fmt.Errorf("delivery activation effects: claim: %w", err)
	}
	// RETURNING keeps no order.
	sort.Slice(rows, func(i, j int) bool { return claimedBefore(rows[i], rows[j]) })
	var failed []error
	for _, r := range rows {
		e := DeliveryActivationEffect{
			EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid), OperationID: pgtypeUUIDToString(r.OperationID),
			TenantID: r.TenantID, ProjectID: r.ProjectID, Environment: r.Environment, ReleaseID: r.ReleaseID,
			BuildID: r.BuildID, DurationSeconds: int(r.DurationSeconds),
			ReleaseCreatedAt: r.ReleaseCreatedAt.Time, ActivatedAt: r.ActivatedAt.Time,
		}
		run(e)
		// The effects ran: their delete goes on through a shutdown, for a bounded time, so
		// that a stopping consumer does not leave them to run again.
		// No row: the lease ended and another consumer claimed the activation, and runs it.
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), effectDeleteTimeout)
		// The delete is one statement, so it has committed when it returns.
		n, err := q.DeleteDeliveryActivationEffects(delCtx, s.DB.Pool, generated.DeleteDeliveryActivationEffectsParams{
			EnvironmentUid: r.EnvironmentUid, OperationID: r.OperationID, ClaimedUntil: r.ClaimedUntil,
		})
		cancel()
		if err != nil {
			failed = append(failed, fmt.Errorf("delivery activation effects: delete operation %s: %w", pgtypeUUIDToString(r.OperationID), err))
			continue
		}
		if n == 1 {
			deleted(e)
		}
	}
	return len(rows), errors.Join(failed...)
}

// effectDeleteTimeout bounds the delete of one activation whose effects ran.
const effectDeleteTimeout = 10 * time.Second

// claimedBefore orders two claimed activations as the claim took them.
func claimedBefore(a, b generated.DeliveryActivationEffect) bool {
	if !a.ActivatedAt.Time.Equal(b.ActivatedAt.Time) {
		return a.ActivatedAt.Time.Before(b.ActivatedAt.Time)
	}
	if c := bytes.Compare(a.EnvironmentUid.Bytes[:], b.EnvironmentUid.Bytes[:]); c != 0 {
		return c < 0
	}
	return bytes.Compare(a.OperationID.Bytes[:], b.OperationID.Bytes[:]) < 0
}
