// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/events"
)

// The activation of a deploy delivered through the operator (#1664). The decision worker
// ends the operation and moves the release to ACTIVE in the database; DeliveryActivation
// writes, in the same transaction, what ActivationKernel.Activate writes for the GitOps
// path: the environment target and the deploy.live and deploy.completed events the CLI and
// the dashboard stream. The deploy metrics and the release activated callback run outside
// the transaction, from DeliveryActivationEffects, which reads what the activation queued.

// DeliveryTargetStore points an environment target at a delivered release.
type DeliveryTargetStore interface {
	SetDelivered(ctx context.Context, tx db.DBTX, tenantID, projectID, env, releaseID, updatedBy, correlationID string) error
}

// DeliveryEffectsRecorder queues an activation's effects in the decision's transaction.
type DeliveryEffectsRecorder interface {
	Record(ctx context.Context, tx db.DBTX, e store.DeliveryActivationEffect) error
}

// DeliveryActivation is the announcer of the delivery outbox (store.DeliveryActivationAnnouncer).
// BaseDomain and PublicDomain compose the apps' URLs in deploy.completed as the GitOps
// activation does, so `loopscale deploy` and `loopscale status` name the same URL.
type DeliveryActivation struct {
	EnvTargets   DeliveryTargetStore
	Effects      DeliveryEffectsRecorder
	BaseDomain   string
	PublicDomain string
}

var _ store.DeliveryActivationAnnouncer = DeliveryActivation{}

// AnnounceDeliveryActivation writes, in tx, the target, deploy.live, deploy.completed and
// the activation's effects. Any error rolls the decision back: the next pass decides again.
func (a DeliveryActivation) AnnounceDeliveryActivation(ctx context.Context, tx db.DBTX, deploy store.DeliveredDeploy) error {
	r := deploy.Release
	if r == nil {
		return fmt.Errorf("delivery activation: operation %s names no release", deploy.OperationID)
	}
	duration := max(int(time.Since(r.CreatedAt).Seconds()), 0)
	if err := a.EnvTargets.SetDelivered(ctx, tx, r.TenantID, r.ProjectID, r.Environment, r.ID, r.CreatedBy, r.CorrelationID); err != nil {
		return fmt.Errorf("delivery activation: set the target of %s/%s: %w", r.ProjectID, r.Environment, err)
	}
	events := store.NewPostgresEventStore(tx, tx)
	if _, err := events.Append(ctx, r.BuildID, "deploy.live", liveEventData(r)); err != nil {
		return fmt.Errorf("delivery activation: deploy.live of build %s: %w", r.BuildID, err)
	}
	apps := releaseAppsToActivationApps(r, a.BaseDomain, a.PublicDomain)
	if _, err := events.Append(ctx, r.BuildID, "deploy.completed", completedEventData(r, apps, duration)); err != nil {
		return fmt.Errorf("delivery activation: deploy.completed of build %s: %w", r.BuildID, err)
	}
	if err := a.Effects.Record(ctx, tx, store.DeliveryActivationEffect{
		EnvironmentUID: deploy.EnvironmentUID, OperationID: deploy.OperationID, TenantID: r.TenantID,
		ProjectID: r.ProjectID, Environment: r.Environment, ReleaseID: r.ID, BuildID: r.BuildID,
		DurationSeconds: duration, ReleaseCreatedAt: r.CreatedAt,
	}); err != nil {
		return fmt.Errorf("delivery activation: %w", err)
	}
	return nil
}

// AnnounceDeliveryRollback points, in tx, the environment target at the release the rollback
// brought back, as the GitOps rollback does (RollbackOrchestrator.activateTarget). A rollback
// is no deploy: it writes no deploy events and queues no deploy effects, and the rollback
// counter counts it (deliverydecision.RollbackCounter).
func (a DeliveryActivation) AnnounceDeliveryRollback(ctx context.Context, tx db.DBTX, rollback store.DeliveredRollback) error {
	if err := a.EnvTargets.SetDelivered(ctx, tx, rollback.TenantID, rollback.ProjectID, rollback.Environment,
		rollback.ReleaseID, rollback.RequestedBy, rollback.CorrelationID); err != nil {
		return fmt.Errorf("delivery rollback: set the target of %s/%s: %w", rollback.ProjectID, rollback.Environment, err)
	}
	return nil
}

// AnnounceDeliveryFailure writes, in tx, the deploy.failed the CLI and the dashboard end a
// failed deploy on, with reason_code PROGRESS_DEADLINE_EXCEEDED and the reason that names
// what held the deploy back, as the release reaper writes a deploy it times out (#1630). The
// build's deploy error reads it. Any error rolls the failure back: the next pass decides
// again.
func (a DeliveryActivation) AnnounceDeliveryFailure(ctx context.Context, tx db.DBTX, deploy store.FailedDeploy) error {
	r := deploy.Release
	if r == nil {
		return fmt.Errorf("delivery failure: operation %s names no release", deploy.OperationID)
	}
	data := events.SafeJSONMarshal(map[string]string{
		"deploy_id":   deriveDeployID(r.ID),
		"release_id":  r.ID,
		"status":      "failed",
		"reason":      deploy.Reason,
		"reason_code": string(events.FailureProgressDeadline),
		"error":       deploy.Reason,
	})
	if _, err := store.NewPostgresEventStore(tx, tx).Append(ctx, r.BuildID, "deploy.failed", data); err != nil {
		return fmt.Errorf("delivery failure: deploy.failed of build %s: %w", r.BuildID, err)
	}
	return nil
}

// DeliveryEffectsQueue is the queue DeliveryActivationEffects consumes.
type DeliveryEffectsQueue interface {
	Consume(ctx context.Context, batch int, lease time.Duration, run, deleted func(store.DeliveryActivationEffect)) (int, error)
}

const (
	// DefaultDeliveryEffectsInterval is the pause between two passes of the consumer.
	DefaultDeliveryEffectsInterval = 2 * time.Second
	// DefaultDeliveryEffectsBatch is how many activations one claim of a pass takes.
	DefaultDeliveryEffectsBatch = 5
	// DefaultDeliveryEffectsCallbackTimeout bounds one release activated callback, as the
	// GitOps activation bounds it.
	DefaultDeliveryEffectsCallbackTimeout = releaseActivatedTimeout
	// DefaultDeliveryEffectsLease is how long a claim holds its activations: the batch's
	// callbacks, one after the other, end well before it.
	DefaultDeliveryEffectsLease = 5 * time.Minute
)

// DeliveryActivationEffects runs the effects of delivery activations outside their
// transaction: the deploy metrics and the release activated callback, at least once each.
// Interval, Batch, CallbackTimeout and Lease take their defaults when zero. The lease must
// outlast a batch of callbacks that each run to their timeout.
type DeliveryActivationEffects struct {
	Queue           DeliveryEffectsQueue
	Interval        time.Duration
	Batch           int
	CallbackTimeout time.Duration
	Lease           time.Duration
	Logger          *slog.Logger
}

// Start runs a pass every Interval until ctx is done.
func (c *DeliveryActivationEffects) Start(ctx context.Context) {
	interval := c.Interval
	if interval <= 0 {
		interval = DefaultDeliveryEffectsInterval
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if _, err := c.Pass(ctx); err != nil && ctx.Err() == nil && c.Logger != nil {
			c.Logger.Error("delivery activation effects pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Pass runs the effects of every activation queued and not claimed, a batch per claim, and
// returns how many it ran.
func (c *DeliveryActivationEffects) Pass(ctx context.Context) (int, error) {
	batch, timeout, lease := c.Batch, c.CallbackTimeout, c.Lease
	if batch <= 0 {
		batch = DefaultDeliveryEffectsBatch
	}
	if timeout <= 0 {
		timeout = DefaultDeliveryEffectsCallbackTimeout
	}
	if lease <= 0 {
		lease = DefaultDeliveryEffectsLease
	}
	if lease <= time.Duration(batch)*timeout {
		return 0, fmt.Errorf("delivery activation effects: a lease of %s does not outlast %d callbacks of %s: another consumer would run them again", lease, batch, timeout)
	}
	total := 0
	for {
		n, err := c.Queue.Consume(ctx, batch, lease,
			func(e store.DeliveryActivationEffect) { runDeliveryEffects(ctx, e, timeout) }, countDeliveredDeploy)
		total += n
		if err != nil {
			return total, fmt.Errorf("delivery activation effects: %w", err)
		}
		if n < batch || ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}

// runDeliveryEffects is the callback ActivationKernel.Activate runs after the activation
// commits, for at most timeout. It runs at least once: to its end before the activation
// leaves the queue, so a consumer that stops while it runs leaves the activation to the next
// claim. The callback sets the commit's deploy status on GitHub, keyed by the commit and the
// status context, so a second delivery writes the same status again.
func runDeliveryEffects(ctx context.Context, e store.DeliveryActivationEffect, timeout time.Duration) {
	callReleaseActivated(ctx, timeout, e.TenantID, e.ProjectID, e.BuildID, e.Environment)
}

// countDeliveredDeploy records the metrics of one succeeded deploy once its activation left
// the queue. A count runs after the delete commits and never before, so a consumer that
// stops in between loses a count and never counts one twice.
func countDeliveredDeploy(e store.DeliveryActivationEffect) {
	observeActivation(e.TenantID, e.Environment, e.ActivatedAt.Sub(e.ReleaseCreatedAt), e.DurationSeconds)
}
