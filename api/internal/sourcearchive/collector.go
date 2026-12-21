// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Stored names one archive object: a tenant's digest.
type Stored struct {
	TenantID string
	Digest   string
}

// CollectableStore is what the collector asks of the registry.
type CollectableStore interface {
	// CollectableDigests lists at most max archives that no build references
	// and no stage or build used since unusedSince.
	CollectableDigests(ctx context.Context, unusedSince time.Time, max int) ([]Stored, error)
	// Collect deletes every reference of one archive, if it is still
	// collectable, and runs removeObject before its transaction commits, under
	// the lock a stage takes to record the archive. It reports whether it
	// deleted anything; when removeObject fails nothing is deleted.
	Collect(ctx context.Context, s Stored, unusedSince time.Time, removeObject func(context.Context) error) (bool, error)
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

// RunOnce collects one batch and returns how many archives it deleted. An
// archive that fails is logged and left for the next run.
func (c *Collector) RunOnce(ctx context.Context) (int, error) {
	keep, _, batch, now, logger := c.settings()
	unusedSince := now().Add(-keep)
	candidates, err := c.Store.CollectableDigests(ctx, unusedSince, batch)
	if err != nil {
		return 0, fmt.Errorf("source collector: list collectable archives: %w", err)
	}
	deleted := 0
	for _, s := range candidates {
		key := ObjectKey(s.TenantID, s.Digest)
		gone, err := c.Store.Collect(ctx, s, unusedSince, func(ctx context.Context) error {
			return c.Objects.Remove(ctx, c.Bucket, key)
		})
		if err != nil {
			logger.Error("source collector: archive kept after a failure", "tenant_id", s.TenantID, "key", key, "error", err)
			continue
		}
		if gone {
			deleted++
		}
	}
	return deleted, nil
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
