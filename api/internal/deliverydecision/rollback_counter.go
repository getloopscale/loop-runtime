// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliverydecision

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

const (
	// DefaultRollbackCountInterval is the pause between two passes of the rollback counter.
	// A rollback ends at most this late in the counter.
	DefaultRollbackCountInterval = 15 * time.Second
	// DefaultRollbackCountBatch is how many rollbacks one claim of a pass takes.
	DefaultRollbackCountBatch = 100
)

// RollbackStore is what the rollback counter needs of the delivery outbox, on the worker
// pool.
type RollbackStore interface {
	// ClaimEndedRollbacks marks at most limit rollbacks through the outbox whose record
	// closed and that no claim took yet as counted, and returns them. A row another claim
	// holds is skipped, so two claims at once never return the same rollback.
	ClaimEndedRollbacks(ctx context.Context, limit int) ([]ports.EndedDeliveryRollback, error)
}

// RollbackCounter counts the rollbacks through the outbox in loop_runtime_rollbacks_total.
// Such a rollback ends in the database, in the transaction that ends its operation, where no
// Go code runs; a GitOps rollback is counted by the rollback orchestrator instead. Interval
// and Batch take their defaults when zero.
type RollbackCounter struct {
	Store    RollbackStore
	Interval time.Duration
	Batch    int
	Logger   *slog.Logger
}

// Pass counts every ended rollback no pass counted yet and returns how many it counted. Each
// claim commits before its rollbacks are counted, so a rollback is never counted twice.
func (c *RollbackCounter) Pass(ctx context.Context) (int, error) {
	batch := c.Batch
	if batch <= 0 {
		batch = DefaultRollbackCountBatch
	}
	counted := 0
	for {
		ended, err := c.Store.ClaimEndedRollbacks(ctx, batch)
		if err != nil {
			return counted, fmt.Errorf("rollback counter: claim the ended rollbacks: %w", err)
		}
		for _, r := range ended {
			outcome := metrics.RollbackFailed
			if r.Succeeded {
				outcome = metrics.RollbackSucceeded
			}
			metrics.RollbacksTotal.WithLabelValues(r.TenantID, r.Environment, outcome).Inc()
		}
		counted += len(ended)
		if len(ended) < batch {
			return counted, nil
		}
	}
}

// Start runs a pass every Interval until ctx is done.
func (c *RollbackCounter) Start(ctx context.Context) {
	interval := c.Interval
	if interval <= 0 {
		interval = DefaultRollbackCountInterval
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if _, err := c.Pass(ctx); err != nil && ctx.Err() == nil && c.Logger != nil {
			c.Logger.Error("rollback counter pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
