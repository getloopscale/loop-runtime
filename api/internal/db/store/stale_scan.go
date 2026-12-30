// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// StaleReleaseRow is a release that has sat in READY or PENDING past a cutoff.
// Which timeout event it deserves is the reaper's decision, not this query's.
type StaleReleaseRow struct {
	ID, Status, TenantID, ProjectID, Environment, BuildID string
}

// StaleBuildRow is a build that has sat in a timed phase past its cutoff.
type StaleBuildRow struct {
	ID, Status string
}

// StaleBuildCutoffs are the instants before which a build in each timed phase
// is stale. QUEUED is measured from created_at, the others from started_at.
type StaleBuildCutoffs struct {
	QueuedBefore, RunningBefore, ReleasingBefore, CancellingBefore time.Time
}

// PostgresStaleScanner finds rows the reapers must time out. The queries are
// scoped to one cell (roadmap 03); an empty cell means every cell — how the API
// runs its loops (#447, #450). Both are capped at 100 rows, oldest first.
type PostgresStaleScanner struct {
	DB db.DBTX
}

// StaleReleaseRows returns releases in READY created before readyBefore and in
// PENDING created before pendingBefore, in cellID or — when cellID is empty — in
// every cell, which is how the API runs its loops (#447). A cell filter uses
// idx_releases_cell_status_created (migration 000029). A release a delivery
// deploy or promote names is never stale: it moves with the end of its
// operation, in the same transaction, however long the operation takes (#1649).
func (s *PostgresStaleScanner) StaleReleaseRows(ctx context.Context, cellID string, readyBefore, pendingBefore time.Time) ([]StaleReleaseRow, error) {
	const query = `
		SELECT r.id, r.status, r.tenant_id, r.project_id, r.environment, r.build_id FROM releases r
		WHERE ($3 = '' OR r.cell_id = $3)
		  AND ((r.status = 'READY' AND r.created_at < $1)
		    OR (r.status = 'PENDING' AND r.created_at < $2))
		  AND NOT EXISTS (
		    SELECT 1 FROM delivery_operations o
		    WHERE o.tenant_id = r.tenant_id AND o.release_id = r.id AND o.operation_kind IN ('deploy', 'promote'))
		ORDER BY r.created_at ASC
		LIMIT 100
	`
	rows, err := s.DB.Query(ctx, query, readyBefore, pendingBefore, cellID)
	if err != nil {
		return nil, fmt.Errorf("find stale releases: %w", err)
	}
	defer rows.Close()

	var result []StaleReleaseRow
	for rows.Next() {
		var r StaleReleaseRow
		if err := rows.Scan(&r.ID, &r.Status, &r.TenantID, &r.ProjectID, &r.Environment, &r.BuildID); err != nil {
			return nil, fmt.Errorf("scan stale release: %w", err)
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

// StaleBuildRows returns builds in QUEUED, RUNNING, RELEASING or CANCELLING
// past their cutoff. A RELEASING build whose release a delivery operation names,
// and that operation is live or succeeded, is never stale: its deploy was handed to
// the cell, the reconcile completes the build, and failing it here would report a
// failure for a deploy the cell runs. An operation that ended without succeeding
// leaves its build to the cutoff.
func (s *PostgresStaleScanner) StaleBuildRows(ctx context.Context, cellID string, cutoffs StaleBuildCutoffs) ([]StaleBuildRow, error) {
	const query = `
		SELECT id, status FROM builds
		WHERE ($5 = '' OR cell_id = $5)
		  AND ((status = 'QUEUED' AND created_at < $1)
		    OR (status = 'RUNNING' AND started_at < $2)
		    OR (status = 'RELEASING' AND started_at < $3)
		    OR (status = 'CANCELLING' AND started_at < $4))
		  AND NOT (status = 'RELEASING' AND EXISTS (
		      SELECT 1 FROM releases r JOIN delivery_operations o
		          ON o.tenant_id = r.tenant_id AND o.release_id = r.id
		      WHERE r.build_id = builds.id AND r.tenant_id = builds.tenant_id
		          AND o.state IN ('pending', 'in_flight', 'succeeded')))
		ORDER BY created_at ASC
		LIMIT 100
	`
	rows, err := s.DB.Query(ctx, query,
		cutoffs.QueuedBefore, cutoffs.RunningBefore, cutoffs.ReleasingBefore, cutoffs.CancellingBefore,
		cellID)
	if err != nil {
		return nil, fmt.Errorf("find stale builds: %w", err)
	}
	defer rows.Close()

	var result []StaleBuildRow
	for rows.Next() {
		var r StaleBuildRow
		if err := rows.Scan(&r.ID, &r.Status); err != nil {
			return nil, fmt.Errorf("scan stale build: %w", err)
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
