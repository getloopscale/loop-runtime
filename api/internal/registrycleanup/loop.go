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
	// LiveProjects returns which of refs name a project that exists or whose deletion runs.
	LiveProjects(ctx context.Context, refs []string) (map[string]bool, error)
	Queue(ctx context.Context, r ports.QueuedRegistryRepository, reason string) error
}

// Repositories lists the tenant repositories of the registry, all or a project's, and
// deletes one; found is false when it was already gone.
type Repositories interface {
	Repositories(ctx context.Context) ([]Repository, error)
	ProjectRepositories
}

const (
	drainInterval = 30 * time.Second
	drainBatch    = 20
	drainLease    = 5 * time.Minute
	minBackoff    = time.Minute
	maxBackoff    = time.Hour
	// sweepSettle leaves alone a repository created in the last hour: the API creates it
	// after it records the build, so its project is already live, and the hour covers any
	// lag between the registry and the database.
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
	// A path that is not <tenant>/<project id>/<app>, such as one queued under the old
	// <tenant>/<project>-<app> naming, can never be deleted as a tenant repository: retrying it
	// would keep it in the queue for ever.
	if err := checkTenantPath(r.RepositoryPath); err != nil {
		metrics.RegistryRepositoryDeletions.WithLabelValues(r.Reason, "invalid_path").Inc()
		log.Error("registry cleanup: the queued path is not a tenant repository, dropping it", "error", err)
		if err := l.Queue.Drop(ctx, r); err != nil {
			log.Error("registry cleanup: drop from the queue", "error", err)
		}
		return
	}
	inUse, err := l.Queue.InUse(ctx, r)
	if err == nil && inUse {
		metrics.RegistryRepositoryDeletions.WithLabelValues(r.Reason, "in_use").Inc()
		log.Warn("registry cleanup: the repository's project exists, keeping it")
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

// Sweep lists the registry and queues the repositories whose project id no longer exists,
// older than the settle time, at most sweepBatch of them; with DryRun it only reports them.
// It returns how many it found.
func (l *Loop) Sweep(ctx context.Context) (int, error) {
	all, err := l.Repositories.Repositories(ctx)
	if err != nil {
		return 0, err
	}
	settled := l.now().Add(-sweepSettle)
	var old []Repository
	seen := map[string]bool{}
	var refs []string
	for _, r := range all {
		if !r.CreatedAt.Before(settled) {
			continue
		}
		old = append(old, r)
		if !seen[r.ProjectRef] {
			seen[r.ProjectRef] = true
			refs = append(refs, r.ProjectRef)
		}
	}
	if len(old) == 0 {
		return 0, nil
	}
	live, err := l.Queue.LiveProjects(ctx, refs)
	if err != nil {
		return 0, err
	}
	found := 0
	for _, r := range old {
		if live[r.ProjectRef] || found == sweepBatch {
			continue
		}
		found++
		log := l.Logger.With("repository", r.Path, "tenant_id", r.TenantID, "project_ref", r.ProjectRef)
		if l.DryRun {
			metrics.RegistryRepositoryDeletions.WithLabelValues(ports.RegistryDeletionSweep, "would_delete").Inc()
			log.Info("registry cleanup: dry run, would delete the repository of a deleted project")
			continue
		}
		queued := ports.QueuedRegistryRepository{RepositoryPath: r.Path, TenantID: r.TenantID, ProjectRef: r.ProjectRef}
		if err := l.Queue.Queue(ctx, queued, ports.RegistryDeletionSweep); err != nil {
			return 0, err
		}
		log.Info("registry cleanup: queued the repository of a deleted project")
	}
	return found, nil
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
