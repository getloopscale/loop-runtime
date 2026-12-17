// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
)

// QueuedScaleSync is an environment whose saved scale waits for the sync that
// carries it to the cell (migration 000079).
type QueuedScaleSync struct {
	TenantID    string
	ProjectID   string
	Environment string
	// RequestedAt names this request: a scale queued again since moves it, and
	// the row is then neither removed nor deferred for the older one.
	RequestedAt time.Time
	Attempts    int32
}

// PostgresScaleSyncQueue stores the queue. Enqueue runs on the request pool,
// under the caller's tenant; the other methods run on the cross-tenant pool of
// the scale sync loop.
type PostgresScaleSyncQueue struct {
	DB db.DBTX
}

// Enqueue queues the environment, or makes its row due again.
func (q *PostgresScaleSyncQueue) Enqueue(ctx context.Context, tenantID, projectID, environment string) error {
	err := generated.New().EnqueueScaleSync(ctx, db.Generated(q.DB), generated.EnqueueScaleSyncParams{
		TenantID: tenantID, ProjectID: projectID, Environment: environment,
	})
	if err != nil {
		return fmt.Errorf("scale sync queue: enqueue %s/%s: %w", projectID, environment, err)
	}
	return nil
}

// Due returns up to limit queued environments whose next try is due.
func (q *PostgresScaleSyncQueue) Due(ctx context.Context, limit int32) ([]QueuedScaleSync, error) {
	rows, err := generated.New().ListDueScaleSyncs(ctx, db.Generated(q.DB), limit)
	if err != nil {
		return nil, fmt.Errorf("scale sync queue: list due: %w", err)
	}
	out := make([]QueuedScaleSync, 0, len(rows))
	for _, r := range rows {
		out = append(out, QueuedScaleSync{
			TenantID: r.TenantID, ProjectID: r.ProjectID, Environment: r.Environment,
			RequestedAt: r.RequestedAt.Time, Attempts: r.Attempts,
		})
	}
	return out, nil
}

// Done removes the request once its sync started.
func (q *PostgresScaleSyncQueue) Done(ctx context.Context, item QueuedScaleSync) error {
	err := generated.New().DeleteScaleSync(ctx, db.Generated(q.DB), generated.DeleteScaleSyncParams{
		TenantID: item.TenantID, ProjectID: item.ProjectID, Environment: item.Environment,
		RequestedAt: pgtype.Timestamptz{Time: item.RequestedAt, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("scale sync queue: remove %s/%s: %w", item.ProjectID, item.Environment, err)
	}
	return nil
}

// Defer records a failed try and when to try again.
func (q *PostgresScaleSyncQueue) Defer(ctx context.Context, item QueuedScaleSync, next time.Time, lastError string) error {
	err := generated.New().DeferScaleSync(ctx, db.Generated(q.DB), generated.DeferScaleSyncParams{
		TenantID: item.TenantID, ProjectID: item.ProjectID, Environment: item.Environment,
		RequestedAt:   pgtype.Timestamptz{Time: item.RequestedAt, Valid: true},
		NextAttemptAt: pgtype.Timestamptz{Time: next, Valid: true},
		LastError:     lastError,
	})
	if err != nil {
		return fmt.Errorf("scale sync queue: defer %s/%s: %w", item.ProjectID, item.Environment, err)
	}
	return nil
}
