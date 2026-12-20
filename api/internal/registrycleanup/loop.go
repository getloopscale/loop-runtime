// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrycleanup

import (
	"context"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Queue is the store of repositories waiting to be deleted (migration 000088).
type Queue interface {
	ClaimDue(ctx context.Context, batch int32, lease time.Duration) ([]ports.QueuedRegistryRepository, error)
	InUse(ctx context.Context, r ports.QueuedRegistryRepository) (bool, error)
	MarkDeleted(ctx context.Context, r ports.QueuedRegistryRepository) error
	Drop(ctx context.Context, r ports.QueuedRegistryRepository) error
	Defer(ctx context.Context, r ports.QueuedRegistryRepository, next time.Time, lastError string) error
	SweepCandidates(ctx context.Context, settle time.Duration, batch int32) ([]ports.QueuedRegistryRepository, error)
	Queue(ctx context.Context, r ports.QueuedRegistryRepository, reason string) error
}

// Repositories deletes a tenant repository; found is false when it was already gone.
type Repositories interface {
	DeleteRepository(ctx context.Context, path string) (found bool, err error)
}

const (
	drainInterval = 30 * time.Second
	drainBatch    = 20
	drainLease    = 5 * time.Minute
	minBackoff    = time.Minute
	maxBackoff    = time.Hour
	// sweepSettle leaves alone a repository pushed to in the last hour, so a project deleted
	// and created again under its name has time to show as live.
	sweepSettle   = time.Hour
	sweepInterval = time.Hour
	sweepBatch    = 100
)

// Loop drains the queue and, every hour, sweeps for repositories of deleted projects. It
// runs on the leader. With DryRun the sweep logs and counts what it would queue and queues
// nothing; the queue itself is drained either way.
type Loop struct {
	Queue        Queue
	Repositories Repositories
	DryRun       bool
	Logger       *slog.Logger
	Now          func() time.Time
}

// Start runs the loop until ctx is done.
func (l *Loop) Start(ctx context.Context) {
	drain := time.NewTicker(drainInterval)
	defer drain.Stop()
	sweep := time.NewTicker(sweepInterval)
	defer sweep.Stop()
	l.sweepLogged(ctx)
	for {
		if err := l.Drain(ctx); err != nil && ctx.Err() == nil {
			l.Logger.Error("registry cleanup: read the queue", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			l.sweepLogged(ctx)
		case <-drain.C:
		}
	}
}

func (l *Loop) sweepLogged(ctx context.Context) {
	found, err := l.Sweep(ctx)
	switch {
	case err != nil && ctx.Err() == nil:
		l.Logger.Error("registry cleanup: sweep", "error", err)
	case found > 0:
		l.Logger.Info("registry cleanup: sweep found repositories of deleted projects", "found", found, "dry_run", l.DryRun)
	}
}

// Drain deletes the due repositories once each.
func (l *Loop) Drain(ctx context.Context) error {
	due, err := l.Queue.ClaimDue(ctx, drainBatch, drainLease)
	if err != nil {
		return err
	}
	for _, r := range due {
		l.deleteOne(ctx, r)
	}
	return nil
}

func (l *Loop) deleteOne(ctx context.Context, r ports.QueuedRegistryRepository) {
	log := l.Logger.With("repository", r.RepositoryPath, "tenant_id", r.TenantID, "reason", r.Reason, "attempts", r.Attempts)
	inUse, err := l.Queue.InUse(ctx, r)
	if err == nil && inUse {
		metrics.RegistryRepositoryDeletions.WithLabelValues(r.Reason, "in_use").Inc()
		log.Warn("registry cleanup: a live project pushed to the repository, keeping it")
		if err := l.Queue.Drop(ctx, r); err != nil {
			log.Error("registry cleanup: drop from the queue", "error", err)
		}
		return
	}
	var found bool
	if err == nil {
		found, err = l.Repositories.DeleteRepository(ctx, r.RepositoryPath)
	}
	if err != nil {
		next := l.now().Add(backoff(r.Attempts))
		metrics.RegistryRepositoryDeletions.WithLabelValues(r.Reason, "failed").Inc()
		log.Warn("registry cleanup: delete failed, trying again", "error", err, "next_attempt_at", next)
		if derr := l.Queue.Defer(ctx, r, next, err.Error()); derr != nil {
			log.Error("registry cleanup: defer", "error", derr)
		}
		return
	}
	result := "deleted"
	if !found {
		result = "not_found"
	}
	metrics.RegistryRepositoryDeletions.WithLabelValues(r.Reason, result).Inc()
	log.Info("registry cleanup: repository deleted", "result", result)
	if err := l.Queue.MarkDeleted(ctx, r); err != nil {
		log.Error("registry cleanup: mark deleted", "error", err)
	}
}

// Sweep finds repositories whose project the database confirms deleted and queues them,
// or with DryRun only reports them. It returns how many it found.
func (l *Loop) Sweep(ctx context.Context) (int, error) {
	candidates, err := l.Queue.SweepCandidates(ctx, sweepSettle, sweepBatch)
	if err != nil {
		return 0, err
	}
	for _, c := range candidates {
		log := l.Logger.With("repository", c.RepositoryPath, "tenant_id", c.TenantID, "project", c.ProjectName)
		if l.DryRun {
			metrics.RegistryRepositoryDeletions.WithLabelValues(ports.RegistryDeletionSweep, "would_delete").Inc()
			log.Info("registry cleanup: dry run, would delete the repository of a deleted project")
			continue
		}
		if err := l.Queue.Queue(ctx, c, ports.RegistryDeletionSweep); err != nil {
			return 0, err
		}
		log.Info("registry cleanup: queued the repository of a deleted project")
	}
	return len(candidates), nil
}

func (l *Loop) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func backoff(attempts int) time.Duration {
	b := minBackoff
	for i := 1; i < attempts && b < maxBackoff; i++ {
		b *= 2
	}
	return min(b, maxBackoff)
}
