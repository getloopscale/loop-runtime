// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package tenants carries out a tenant's deletion once its grace period ends (#874).
package tenants

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// DeletionQueue is the store of tenant deletions the worker drives (migration 000129).
type DeletionQueue interface {
	ClaimDue(ctx context.Context, batch int32, lease time.Duration) ([]ports.TenantDeletionClaim, error)
	SetStep(ctx context.Context, c ports.TenantDeletionClaim, step string) error
	Defer(ctx context.Context, c ports.TenantDeletionClaim, next time.Time, b ports.TenantDeletionBlocker) error
	ListProjects(ctx context.Context, tenantID string) ([]ports.TenantProjectRef, error)
	Purge(ctx context.Context, c ports.TenantDeletionClaim) (ports.TenantPurgeCounts, error)
}

// ProjectDeletions opens and lists project deletions (projects.DeletionScheduler): a tenant's
// projects go through the same deletion as a project deleted on its own, which retires
// their environments in every cell.
type ProjectDeletions interface {
	Schedule(ctx context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error)
	ListActive(ctx context.Context, tenantID string) ([]ports.ProjectDeletion, error)
}

// TenantObject deletes the tenant's Tenant object on the core cluster. The operator's
// finalizer removes the tenant-level resources (GitOps repositories, Argo CD project, build
// namespaces) before the object goes. Delete is idempotent and reports whether the object
// is gone.
type TenantObject interface {
	DeleteTenant(ctx context.Context, tenantID string) (gone bool, err error)
}

// The steps of a tenant deletion, as recorded in tenants_pending_deletion.step.
const (
	StepProjects     = "projects"
	StepTenantObject = "tenant_object"
	StepPurge        = "purge"
)

const (
	deletionInterval       = 5 * time.Second
	deletionBatch          = 4
	deletionAttemptTimeout = 5 * time.Minute
	// deletionLease outlasts an attempt, so a worker that dies mid-attempt leaves the
	// deletion to another after the lease.
	deletionLease = 10 * time.Minute
	// deletionWait is when to look again while the projects or the Tenant object are still
	// going: waiting is not a failure and has no backoff.
	deletionWait       = 10 * time.Second
	deletionMinBackoff = 10 * time.Second
	deletionMaxBackoff = 15 * time.Minute
)

// requestedByTenantDeletion is who the project deletions a tenant deletion opens name.
const requestedByTenantDeletion = "tenant-deletion"

// DeletionWorker carries out tenant deletions whose grace period ended (#874). It runs on
// the leader. Every attempt runs the steps again from the start, each idempotent:
//
//  1. open a deletion for every project the tenant still has, and wait until none is left
//     and none of the tenant's project deletions runs;
//  2. delete the Tenant object and wait until it is gone;
//  3. purge the tenant's rows and write its tombstone, in one transaction.
//
// A failed attempt is retried with backoff for as long as it fails.
type DeletionWorker struct {
	Queue    DeletionQueue
	Projects ProjectDeletions
	Tenant   TenantObject
	Logger   *slog.Logger
	Now      func() time.Time
}

// Start runs the worker until ctx is done.
func (w *DeletionWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(deletionInterval)
	defer ticker.Stop()
	for {
		if err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			w.Logger.Error("tenant deletion: read the deletions", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RunOnce runs one attempt of every due deletion, concurrently. It returns an error only
// when the deletions cannot be read; a failed attempt is deferred and logged.
func (w *DeletionWorker) RunOnce(ctx context.Context) error {
	due, err := w.Queue.ClaimDue(ctx, deletionBatch, deletionLease)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, c := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.attempt(ctx, c)
		}()
	}
	wg.Wait()
	return nil
}

// waiting says the attempt stopped because something it started is not finished yet.
// waiting ends an attempt that waits for something that ends on its own: the deletion is looked
// at again after deletionWait, without backoff. code and message are what the owner reads.
type waiting struct{ code, message string }

func (e waiting) Error() string { return e.message }

// failure is what an attempt that failed records for the team's owner (#2002): the failures
// the owner or an operator can act on by name, any other as an internal error retried with
// backoff. The full error goes to the worker's log, never to the owner.
func failure(err error) ports.TenantDeletionBlocker {
	b := ports.TenantDeletionBlocker{Kind: ports.TenantDeletionFailed}
	switch {
	case errors.Is(err, ports.ErrTenantHoldsLiveSubscription):
		b.Code = ports.DeletionBlockedLiveSubscription
		b.Message = "This team is the last of its account, and the account's subscription is still active. " +
			"Cancel the subscription under Settings > Billing > Manage billing; the deletion finishes on its own afterwards."
	case errors.Is(err, ports.ErrTenantStillHasDomains):
		b.Code = ports.DeletionBlockedCustomDomains
		b.Message = "Custom domains are still attached to this team after its projects were deleted. " +
			"The deletion is retried automatically; contact support if this stays."
	default:
		b.Code = ports.DeletionBlockedInternal
		b.Message = "An internal error stopped this attempt. The deletion is retried automatically."
	}
	return b
}

func (w *DeletionWorker) attempt(ctx context.Context, c ports.TenantDeletionClaim) {
	log := w.Logger.With("tenant_id", c.TenantID, "attempt", c.Attempts)
	attemptCtx, cancel := context.WithTimeout(dbtx.WithTenantScope(ctx, c.TenantID), deletionAttemptTimeout)
	defer cancel()

	step, counts, err := w.run(attemptCtx, c)
	if errors.Is(err, ports.ErrTenantDeletionLeaseLost) {
		log.Warn("tenant deletion: another worker holds the deletion, stopping", "step", step)
		return
	}
	var wait waiting
	if errors.As(err, &wait) {
		blocker := ports.TenantDeletionBlocker{Kind: ports.TenantDeletionWaiting, Code: wait.code, Message: wait.message}
		if derr := w.Queue.Defer(ctx, c, w.now().Add(deletionWait), blocker); derr != nil {
			log.Warn("tenant deletion: defer", "error", derr)
		}
		return
	}
	if err != nil {
		next := w.now().Add(deletionBackoff(c.Attempts))
		metrics.TenantDeletionAttemptFailures.WithLabelValues(step).Inc()
		log.Warn("tenant deletion: attempt failed, trying again", "step", step, "error", err, "next_attempt_at", next)
		if derr := w.Queue.Defer(ctx, c, next, failure(err)); derr != nil {
			log.Error("tenant deletion: defer", "error", derr)
		}
		return
	}
	metrics.TenantDeletionsCompleted.Inc()
	log.Info("tenant deletion: done", "removed", counts, "took", w.now().Sub(c.StartedAt).Round(time.Second))
}

// run carries out the steps and returns the one it stopped at.
func (w *DeletionWorker) run(ctx context.Context, c ports.TenantDeletionClaim) (string, ports.TenantPurgeCounts, error) {
	if err := w.Queue.SetStep(ctx, c, StepProjects); err != nil {
		return StepProjects, nil, err
	}
	if err := w.deleteProjects(ctx, c); err != nil {
		return StepProjects, nil, err
	}
	if err := w.Queue.SetStep(ctx, c, StepTenantObject); err != nil {
		return StepTenantObject, nil, err
	}
	gone, err := w.Tenant.DeleteTenant(ctx, c.TenantID)
	if err != nil {
		return StepTenantObject, nil, fmt.Errorf("delete the Tenant object: %w", err)
	}
	if !gone {
		return StepTenantObject, nil, waiting{ports.DeletionBlockedTenantObject, "Waiting for the team's cluster resources to be removed."}
	}
	if err := w.Queue.SetStep(ctx, c, StepPurge); err != nil {
		return StepPurge, nil, err
	}
	counts, err := w.Queue.Purge(ctx, c)
	if errors.Is(err, ports.ErrTenantStillHasProjects) {
		return StepPurge, nil, waiting{ports.DeletionBlockedProjectCreated, "A project was created during the deletion; it is deleted first."}
	}
	if errors.Is(err, ports.ErrTenantSubscriptionEnding) {
		return StepPurge, nil, waiting{ports.DeletionBlockedSubscriptionEnding,
			"Waiting for the account's cancelled subscription to end with its billing period; the final period is billed, then the team is removed."}
	}
	if errors.Is(err, ports.ErrTenantHasUnreportedUsage) {
		return StepPurge, nil, waiting{ports.DeletionBlockedUnreportedUsage,
			"Waiting for the team's last usage to be reported to Stripe, so the account is billed for it."}
	}
	if err != nil {
		return StepPurge, nil, err
	}
	return StepPurge, counts, nil
}

// deleteProjects opens a deletion of every project the tenant still has, and returns nil
// only once no project is left and none of the tenant's project deletions runs.
func (w *DeletionWorker) deleteProjects(ctx context.Context, c ports.TenantDeletionClaim) error {
	projects, err := w.Queue.ListProjects(ctx, c.TenantID)
	if err != nil {
		return err
	}
	for _, p := range projects {
		if _, err := w.Projects.Schedule(ctx, ports.ProjectDeletionRequest{
			TenantID: c.TenantID, ProjectID: p.ID, ProjectName: p.Name,
			RequestedBy: requestedByTenantDeletion, CorrelationID: "tenant-deletion-" + c.TenantID,
		}); err != nil {
			return fmt.Errorf("open the deletion of project %s: %w", p.Name, err)
		}
	}
	active, err := w.Projects.ListActive(ctx, c.TenantID)
	if err != nil {
		return fmt.Errorf("list the running project deletions: %w", err)
	}
	if len(projects) > 0 || len(active) > 0 {
		return waiting{ports.DeletionBlockedProjects, fmt.Sprintf("Waiting for %d projects to be deleted.", max(len(projects), len(active)))}
	}
	return nil
}

func (w *DeletionWorker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// deletionBackoff is the wait after the attempts-th failed attempt: 10 s doubling, at most
// 15 minutes.
func deletionBackoff(attempts int) time.Duration {
	backoff := deletionMinBackoff
	for i := 1; i < attempts && backoff < deletionMaxBackoff; i++ {
		backoff *= 2
	}
	return min(backoff, deletionMaxBackoff)
}

// NoDeliveryPlane stands for the project deletions and the Tenant objects of an install
// without a delivery plane (#1912): it has neither projects nor Tenant objects, so a deleted
// team goes straight to the purge.
type NoDeliveryPlane struct{}

// Schedule refuses: a project in an install without a delivery plane is a defect the
// deletion must not pass over.
func (NoDeliveryPlane) Schedule(_ context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	return ports.ProjectDeletion{}, fmt.Errorf("project %s of tenant %s: the install has no delivery plane to delete it from", in.ProjectName, in.TenantID)
}

// ListActive lists no project deletion.
func (NoDeliveryPlane) ListActive(context.Context, string) ([]ports.ProjectDeletion, error) {
	return nil, nil
}

// DeleteTenant reports the Tenant object gone: there is none.
func (NoDeliveryPlane) DeleteTenant(context.Context, string) (bool, error) {
	return true, nil
}
