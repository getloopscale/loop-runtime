// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Stored names one archive of a tenant (TenantID and Digest) and, where an
// object is meant, the object (ObjectID, ObjectKey).
type Stored struct {
	TenantID string
	Digest   string
	ObjectID string
}

// Key is where the object is stored.
func (s Stored) Key() string { return ObjectKey(s.TenantID, s.Digest, s.ObjectID) }

// CollectableStore is what the collector asks of the registry.
type CollectableStore interface {
	// CollectableDigests lists at most max archives that no build references
	// and no publish or build used since unusedSince.
	CollectableDigests(ctx context.Context, unusedSince time.Time, max int) ([]Stored, error)
	// QueueRemoval deletes every reference of one archive, with their
	// publishes in flight, and queues the removal of every object they name, in
	// one transaction, if the archive is still collectable. It reports whether
	// it deleted anything.
	QueueRemoval(ctx context.Context, s Stored, unusedSince time.Time) (bool, error)
	// QueuedRemovals lists at most max objects whose removal is queued, the
	// ones of deleted tenants included.
	QueuedRemovals(ctx context.Context, max int) ([]Stored, error)
	// FinishRemoval runs removeObject for a queued object and then dequeues it,
	// under the lock a publish takes. A failure leaves it queued for the next
	// run, so removeObject must succeed on an object already gone. It reports
	// whether the object was removed.
	FinishRemoval(ctx context.Context, s Stored, removeObject func(context.Context) error) (bool, error)
}

// ObjectRemover deletes one object; the API's S3-compatible client satisfies it.
type ObjectRemover interface {
	Remove(ctx context.Context, bucket, key string) error
}

// Collector deletes source archives by reference, never by age alone. An
// archive stays while a build of any retained age references one of its
// source references, so a redeploy of an old build still finds its source,
// and while it was recorded or resolved within KeepUnused, so an upload that
// was not deployed yet stays deployable.
type Collector struct {
	Store      CollectableStore
	Objects    ObjectRemover
	Bucket     string
	KeepUnused time.Duration
	Interval   time.Duration
	Batch      int
	Logger     *slog.Logger
	Now        func() time.Time
}

// Defaults of a Collector field left zero.
const (
	defaultKeepUnused       = 7 * 24 * time.Hour
	defaultCollectInterval  = time.Hour
	defaultCollectBatchSize = 500
)

func (c *Collector) settings() (keep, interval time.Duration, batch int, now func() time.Time, logger *slog.Logger) {
	keep, interval, batch, now, logger = c.KeepUnused, c.Interval, c.Batch, c.Now, c.Logger
	if keep <= 0 {
		keep = defaultKeepUnused
	}
	if interval <= 0 {
		interval = defaultCollectInterval
	}
	if batch <= 0 {
		batch = defaultCollectBatchSize
	}
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return keep, interval, batch, now, logger
}

// RunOnce queues the removal of one batch of collectable archives, then
// removes one batch of queued objects, and returns how many objects it
// removed. A queued removal that fails stays queued for the next run, which
// may be another process after a restart.
func (c *Collector) RunOnce(ctx context.Context) (int, error) {
	keep, _, batch, now, logger := c.settings()
	unusedSince := now().Add(-keep)
	candidates, err := c.Store.CollectableDigests(ctx, unusedSince, batch)
	if err != nil {
		return 0, fmt.Errorf("source collector: list collectable archives: %w", err)
	}
	for _, s := range candidates {
		if _, err := c.Store.QueueRemoval(ctx, s, unusedSince); err != nil {
			logger.Error("source collector: archive kept after a failure", "tenant_id", s.TenantID, "digest", s.Digest, "error", err)
		}
	}
	queued, err := c.Store.QueuedRemovals(ctx, batch)
	if err != nil {
		return 0, fmt.Errorf("source collector: list queued removals: %w", err)
	}
	removed := 0
	for _, s := range queued {
		key := s.Key()
		gone, err := c.Store.FinishRemoval(ctx, s, func(ctx context.Context) error {
			return c.Objects.Remove(ctx, c.Bucket, key)
		})
		if err != nil {
			logger.Error("source collector: removal left queued after a failure", "tenant_id", s.TenantID, "key", key, "error", err)
			continue
		}
		if gone {
			removed++
		}
	}
	return removed, nil
}

// Start runs RunOnce every Interval until ctx ends.
func (c *Collector) Start(ctx context.Context) {
	keep, interval, _, _, logger := c.settings()
	logger.Info("source collector started", "interval", interval, "keep_unused", keep, "bucket", c.Bucket)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if n, err := c.RunOnce(ctx); err != nil {
			logger.Error("source collector run failed", "error", err)
		} else if n > 0 {
			logger.Info("source collector deleted unreferenced archives", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
