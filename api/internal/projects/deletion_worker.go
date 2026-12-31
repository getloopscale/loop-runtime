// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// DeletionQueue is the store of deletion operations the worker drives (migration 000088).
type DeletionQueue interface {
	ClaimDue(ctx context.Context, batch int32, lease time.Duration) ([]ports.ProjectDeletion, error)
	SetStep(ctx context.Context, d ports.ProjectDeletion, step string) error
	Defer(ctx context.Context, d ports.ProjectDeletion, next time.Time, lastError string) error
	Complete(ctx context.Context, d ports.ProjectDeletion) error
	Counts(ctx context.Context) (int64, time.Duration, error)
}

const (
	deletionInterval = 2 * time.Second
	deletionBatch    = 4
	// deletionAttemptTimeout bounds one attempt; deletionLease outlasts it, so a worker that
	// dies mid-attempt leaves the operation to another after the lease.
	deletionAttemptTimeout = 5 * time.Minute
	deletionLease          = 10 * time.Minute
	deletionMinBackoff     = 10 * time.Second
	deletionMaxBackoff     = 15 * time.Minute
	// deletionWaitInterval is the wait of an attempt that stopped on ErrDeletionWaiting: the
	// runs, cells or domain removals it waits on finish by themselves, so it is not a failure
	// to back off from.
	deletionWaitInterval = 10 * time.Second
)

// DeletionWorker carries out project deletions off the request (#1011). It runs on the
// leader, takes the due operations, and runs each one's steps again (Deleter.Delete is
// idempotent). A failed attempt is retried with backoff for as long as it fails: the
// operation's last error and the metrics say why it is still running.
type DeletionWorker struct {
	Queue   DeletionQueue
	Deleter Deleter
	Logger  *slog.Logger
	Now     func() time.Time
}

// Start runs the worker until ctx is done.
func (w *DeletionWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(deletionInterval)
	defer ticker.Stop()
	for {
		if err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			w.Logger.Error("project deletion: read the operations", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RunOnce runs one attempt of every due operation, concurrently. It returns an error only
// when the operations cannot be read; a failed attempt is deferred and logged.
func (w *DeletionWorker) RunOnce(ctx context.Context) error {
	due, err := w.Queue.ClaimDue(ctx, deletionBatch, deletionLease)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, d := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.attempt(ctx, d)
		}()
	}
	wg.Wait()
	if active, oldest, err := w.Queue.Counts(ctx); err == nil {
		metrics.ProjectDeletionsInProgress.Set(float64(active))
		metrics.ProjectDeletionOldestAge.Set(oldest.Seconds())
	} else {
		w.Logger.Warn("project deletion: count the running deletions", "error", err)
	}
	return nil
}

func (w *DeletionWorker) attempt(ctx context.Context, d ports.ProjectDeletion) {
	log := w.Logger.With("deletion_id", d.ID, "tenant_id", d.TenantID, "project", d.ProjectName,
		"environment", d.Environment, "attempt", d.Attempts)
	// Every store the deleter uses runs under the operation's tenant, as on the request
	// that asked for it.
	attemptCtx, cancel := context.WithTimeout(dbtx.WithTenantScope(ctx, d.TenantID), deletionAttemptTimeout)
	defer cancel()
	step := ""
	_, err := w.Deleter.Delete(attemptCtx, ProjectDeleteInput{
		TenantID: d.TenantID, ProjectID: d.ProjectID, ProjectName: d.ProjectName,
		Environment: d.Environment, Environments: d.Environments,
		DeletedBy: d.RequestedBy, CorrelationID: d.CorrelationID, DeletionID: d.ID,
		Progress: func(s string) {
			step = s
			if err := w.Queue.SetStep(ctx, d, s); err != nil {
				log.Warn("project deletion: record the step", "step", s, "error", err)
			}
		},
	})
	if errors.Is(err, ErrDeletionWaiting) {
		next := w.now().Add(deletionWaitInterval)
		log.Info("project deletion: waiting", "step", step, "reason", err.Error(), "next_attempt_at", next)
		if derr := w.Queue.Defer(ctx, d, next, err.Error()); derr != nil {
			log.Error("project deletion: defer", "error", derr)
		}
		return
	}
	if err != nil {
		next := w.now().Add(deletionBackoff(d.Attempts))
		metrics.ProjectDeletionAttemptFailures.WithLabelValues(step).Inc()
		log.Warn("project deletion: attempt failed, trying again", "step", step, "error", err, "next_attempt_at", next)
		if derr := w.Queue.Defer(ctx, d, next, err.Error()); derr != nil {
			log.Error("project deletion: defer", "error", derr)
		}
		return
	}
	if err := w.Queue.Complete(ctx, d); err != nil {
		// The project is gone; the next attempt finds every step done and completes.
		log.Error("project deletion: mark complete", "error", err)
		return
	}
	metrics.ProjectDeletionsCompleted.Inc()
	log.Info("project deletion: done", "took", w.now().Sub(d.RequestedAt).Round(time.Second))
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
