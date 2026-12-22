// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive

import (
	"context"
	"errors"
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
	// CollectableDigests lists, in (tenant, digest) order after the cursor
	// after, at most max archives that no build references and no publish or
	// build used since unusedSince.
	CollectableDigests(ctx context.Context, unusedSince time.Time, after Stored, max int) ([]Stored, error)
	// QueueRemoval deletes every reference of one archive, with their
	// publishes in flight, and queues the removal of every object they name, in
	// one transaction, if the archive is still collectable. It reports whether
	// it deleted anything.
	QueueRemoval(ctx context.Context, s Stored, unusedSince time.Time) (bool, error)
	// QueuedRemovals lists, in (tenant, object) order after the cursor after,
	// at most max objects whose removal is queued and due by dueBy, the ones of
	// deleted tenants included.
	QueuedRemovals(ctx context.Context, dueBy time.Time, after Stored, max int) ([]QueuedRemoval, error)
	// RecordRemovalFailure keeps a queued removal that failed, counts the
	// failure with its cause and makes it due again at retryAt.
	RecordRemovalFailure(ctx context.Context, s Stored, retryAt time.Time, cause error) error
	// FinishRemoval runs removeObject for a queued object and then dequeues it,
	// under the lock a publish takes. A failure leaves it queued for the next
	// run, so removeObject must succeed on an object already gone. It reports
	// whether the object was removed.
	FinishRemoval(ctx context.Context, s Stored, removeObject func(context.Context) error) (bool, error)
}

// QueuedRemoval is an object whose removal is queued, with the failures of
// the removal so far.
type QueuedRemoval struct {
	Stored
	Attempts int
}

// ErrRunIncomplete reports a run that kept some archives, removals or
// publishes after a failure; what it did is still done, and the next runs try
// the rest again.
var ErrRunIncomplete = errors.New("source archives: run incomplete")

// retryAfter is how long a removal that failed attempts times waits before it
// is tried again: a minute after the first failure, doubling, at most a day.
func retryAfter(attempts int) time.Duration {
	const first, ceiling = time.Minute, 24 * time.Hour
	wait := first
	for i := 1; i < attempts && wait < ceiling; i++ {
		wait *= 2
	}
	return min(wait, ceiling)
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

// RunOnce queues the removal of every collectable archive, then removes every
// queued object that is due, Batch rows a page, each page read after the last
// row of the one before, so a row that keeps failing never hides the rows
// after it. It returns how many objects it removed and, when it kept some
// after a failure, an error wrapping ErrRunIncomplete; it stops early only
// when a page cannot be read or ctx ends. A removal that fails stays queued,
// with the failure counted, and is due again later, after each failure longer
// (retryAfter); the next run may be another process after a restart.
func (c *Collector) RunOnce(ctx context.Context) (int, error) {
	keep, _, batch, now, logger := c.settings()
	unusedSince := now().Add(-keep)
	var kept []error
	for after := (Stored{}); ; {
		candidates, err := c.Store.CollectableDigests(ctx, unusedSince, after, batch)
		if err != nil {
			return 0, fmt.Errorf("source collector: list collectable archives after %s/%s: %w", after.TenantID, after.Digest, err)
		}
		for _, s := range candidates {
			if _, err := c.Store.QueueRemoval(ctx, s, unusedSince); err != nil {
				logger.Error("source collector: archive kept after a failure", "tenant_id", s.TenantID, "digest", s.Digest, "error", err)
				kept = append(kept, fmt.Errorf("queue the removal of %s/%s: %w", s.TenantID, s.Digest, err))
			}
		}
		if len(candidates) < batch {
			break
		}
		after = candidates[len(candidates)-1]
	}

	removed := 0
	dueBy := now()
	for after := (Stored{}); ; {
		queued, err := c.Store.QueuedRemovals(ctx, dueBy, after, batch)
		if err != nil {
			return removed, fmt.Errorf("source collector: list queued removals after %s/%s: %w", after.TenantID, after.ObjectID, err)
		}
		for _, q := range queued {
			gone, err := c.finishRemoval(ctx, q, now, logger)
			if err != nil {
				kept = append(kept, err)
			} else if gone {
				removed++
			}
		}
		if len(queued) < batch {
			break
		}
		after = queued[len(queued)-1].Stored
	}
	if len(kept) > 0 {
		return removed, fmt.Errorf("%w: %d kept after a failure: %w", ErrRunIncomplete, len(kept), errors.Join(kept...))
	}
	return removed, nil
}

// finishRemoval removes one queued object, or records why it could not.
func (c *Collector) finishRemoval(ctx context.Context, q QueuedRemoval, now func() time.Time, logger *slog.Logger) (bool, error) {
	key := q.Key()
	gone, err := c.Store.FinishRemoval(ctx, q.Stored, func(ctx context.Context) error {
		return c.Objects.Remove(ctx, c.Bucket, key)
	})
	if err == nil {
		return gone, nil
	}
	retryAt := now().Add(retryAfter(q.Attempts + 1))
	logger.Error("source collector: removal left queued after a failure",
		"tenant_id", q.TenantID, "key", key, "attempts", q.Attempts+1, "retry_at", retryAt, "error", err)
	if recErr := c.Store.RecordRemovalFailure(ctx, q.Stored, retryAt, err); recErr != nil {
		return false, fmt.Errorf("remove %s: %w; record the failure: %w", key, err, recErr)
	}
	return false, fmt.Errorf("remove %s: %w", key, err)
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
