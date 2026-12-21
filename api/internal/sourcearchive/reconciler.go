// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"time"
)

// Publication is one publish in flight: the attempt a reserve recorded.
type Publication struct {
	ID       string
	TenantID string
	Ref      string
	Digest   string
}

// ReconcileStore is what the reconciler asks of the registry.
type ReconcileStore interface {
	// StalePublications lists at most max publishes that started before
	// startedBefore and never finished, across tenants.
	StalePublications(ctx context.Context, startedBefore time.Time, max int) ([]Publication, error)
	// AbandonPublication drops one unfinished publish, under the archive's
	// lock, with the reference it reserved if that never became resolvable.
	AbandonPublication(ctx context.Context, p Publication) error
	// ObjectAccounted reports whether a reference, a publish in flight or a
	// queued removal accounts for an object, without the archive's lock.
	ObjectAccounted(ctx context.Context, s Stored) (bool, error)
	// RemoveOrphan runs removeObject under the archive's lock if, checked again
	// under it, nothing accounts for the object, and reports whether it did.
	RemoveOrphan(ctx context.Context, s Stored, removeObject func(context.Context) error) (bool, error)
}

// ObjectLister lists and removes objects; the API's S3-compatible client satisfies it.
type ObjectLister interface {
	List(ctx context.Context, bucket, prefix string) ([]string, error)
	ObjectRemover
}

// objectKeyPattern matches ObjectKey: <tenant>/source/sha256/<digest>.tar.gz.
var objectKeyPattern = regexp.MustCompile(`^([^/]+)/source/sha256/([0-9a-f]{64})\.tar\.gz$`)

// Reconciler is the backstop of the publish protocol. The protocol stores an
// object only under its tenant's and its archive's locks, after checking that
// its reservation is still there, so a team deletion or a collection cannot
// interleave with it. What it cannot control is a store request already sent
// when the database connection drops: the object may land after the
// transaction is gone. The reconciler finds such objects: it drops the
// publishes unfinished for longer than StaleAfter, then lists the source keys
// of the bucket, the ones of deleted tenants included, and removes, under the
// archive's lock, each object no reference, publish or queued removal accounts
// for. Every object nothing accounts for is removed by a later run.
type Reconciler struct {
	Store      ReconcileStore
	Objects    ObjectLister
	Bucket     string
	StaleAfter time.Duration
	Interval   time.Duration
	Batch      int
	Logger     *slog.Logger
	Now        func() time.Time
}

// Defaults of a Reconciler field left zero.
const (
	defaultStaleAfter         = 2 * time.Hour
	defaultReconcileInterval  = 6 * time.Hour
	defaultReconcileBatchSize = 1000
)

func (r *Reconciler) settings() (stale, interval time.Duration, batch int, now func() time.Time, logger *slog.Logger) {
	stale, interval, batch, now, logger = r.StaleAfter, r.Interval, r.Batch, r.Now, r.Logger
	if stale <= 0 {
		stale = defaultStaleAfter
	}
	if interval <= 0 {
		interval = defaultReconcileInterval
	}
	if batch <= 0 {
		batch = defaultReconcileBatchSize
	}
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return stale, interval, batch, now, logger
}

// RunOnce abandons one batch of stale publishes, then goes through every
// source key of the bucket, and returns how many orphans it removed. A key it
// cannot settle is left for the next run.
func (r *Reconciler) RunOnce(ctx context.Context) (int, error) {
	stale, _, batch, now, logger := r.settings()
	publications, err := r.Store.StalePublications(ctx, now().Add(-stale), batch)
	if err != nil {
		return 0, fmt.Errorf("source reconciler: list unfinished publishes: %w", err)
	}
	for _, p := range publications {
		if err := r.Store.AbandonPublication(ctx, p); err != nil {
			logger.Error("source reconciler: unfinished publish kept after a failure", "tenant_id", p.TenantID, "publication_id", p.ID, "error", err)
		}
	}
	keys, err := r.Objects.List(ctx, r.Bucket, "")
	if err != nil {
		return 0, fmt.Errorf("source reconciler: list %s: %w", r.Bucket, err)
	}
	removed := 0
	for _, key := range keys {
		m := objectKeyPattern.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		st := Stored{TenantID: m[1], Digest: m[2]}
		accounted, err := r.Store.ObjectAccounted(ctx, st)
		if err != nil {
			logger.Error("source reconciler: object kept after a failure", "key", key, "error", err)
			continue
		}
		if accounted {
			continue
		}
		gone, err := r.Store.RemoveOrphan(ctx, st, func(ctx context.Context) error {
			return r.Objects.Remove(ctx, r.Bucket, key)
		})
		if err != nil {
			logger.Error("source reconciler: orphan kept after a failure", "key", key, "error", err)
			continue
		}
		if gone {
			logger.Info("source reconciler: removed an object nothing accounts for", "key", key)
			removed++
		}
	}
	return removed, nil
}

// Start runs RunOnce every Interval until ctx ends.
func (r *Reconciler) Start(ctx context.Context) {
	stale, interval, _, _, logger := r.settings()
	logger.Info("source reconciler started", "interval", interval, "stale_after", stale, "bucket", r.Bucket)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := r.RunOnce(ctx); err != nil {
			logger.Error("source reconciler run failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
