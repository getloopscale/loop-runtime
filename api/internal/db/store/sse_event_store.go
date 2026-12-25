// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// pruneBatchSize limits how many rows a single DELETE removes to avoid
// long-running locks and I/O spikes when pruning large backlogs.
const pruneBatchSize = 5000

// PostgresEventStore implements ports.EventStore (the SSE event journal)
// over the sse_events table. The HTTP streams in package sse read it through
// the port; this package owns the SQL.
type PostgresEventStore struct {
	queryDB db.QueryExecutor
	execDB  db.ExecQueryExecutor
}

// NewPostgresEventStore creates a new PostgresEventStore.
// queryDB is used for SELECT and INSERT...RETURNING queries.
// execDB is used for DELETE (prune) operations.
func NewPostgresEventStore(queryDB db.QueryExecutor, execDB db.ExecQueryExecutor) *PostgresEventStore {
	return &PostgresEventStore{
		queryDB: queryDB,
		execDB:  execDB,
	}
}

// Append inserts a new event into the sse_events table and returns the
// generated sequential ID. Streams discover it by polling (see pollCadence);
// nothing LISTENs on a notification channel, so Append sends no NOTIFY.
func (s *PostgresEventStore) Append(ctx context.Context, buildID string, eventType string, data json.RawMessage) (int64, error) {
	rows, err := s.queryDB.Query(ctx,
		"INSERT INTO sse_events (build_id, event_type, data) VALUES ($1, $2, $3) RETURNING id",
		buildID, eventType, data,
	)
	if err != nil {
		return 0, fmt.Errorf("event store: append failed: %w", err)
	}
	defer rows.Close()

	if !rows.Next() {
		// A refusal by the server (a trigger, a constraint) arrives here, not from Query.
		if err := rows.Err(); err != nil {
			return 0, fmt.Errorf("event store: append failed: %w", err)
		}
		return 0, fmt.Errorf("event store: append returned no ID")
	}

	var id int64
	if err := rows.Scan(&id); err != nil {
		return 0, fmt.Errorf("event store: scan ID failed: %w", err)
	}

	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("event store: rows error: %w", err)
	}

	return id, nil
}

// AppendOnce inserts an event unless the stream already holds one of that type,
// and reports whether it wrote.
func (s *PostgresEventStore) AppendOnce(ctx context.Context, buildID string, eventType string, data json.RawMessage) (int64, bool, error) {
	return s.appendUnless(ctx, buildID, eventType, data, `
		INSERT INTO sse_events (build_id, event_type, data)
		SELECT $1, $2, $3
		WHERE NOT EXISTS (SELECT 1 FROM sse_events WHERE build_id = $1 AND event_type = $2)
		RETURNING id
	`)
}

// AppendStepOnce inserts a build step event unless the stream already holds one
// of that type for the same attempt of the step, and reports whether it wrote.
// An attempt is a step_name and its started_at: a step Argo retries starts again
// later, so its second attempt is told too.
func (s *PostgresEventStore) AppendStepOnce(ctx context.Context, buildID string, eventType string, data json.RawMessage) (int64, bool, error) {
	return s.appendUnless(ctx, buildID, eventType, data, `
		INSERT INTO sse_events (build_id, event_type, data)
		SELECT $1, $2, $3::jsonb
		WHERE NOT EXISTS (
			SELECT 1 FROM sse_events
			WHERE build_id = $1 AND event_type = $2
			  AND data->>'step_name' = $3::jsonb->>'step_name'
			  AND data->>'started_at' = $3::jsonb->>'started_at')
		RETURNING id
	`)
}

// appendUnless runs a conditional insert that returns the new id, or no row when
// the event is already there. The check and the insert are one decision: the
// transaction takes an advisory lock on (stream, type) first, so two writers
// that reach the same event at the same moment leave one row.
//
// It needs the pgx pool to open that transaction, as PinTenantToCell does.
func (s *PostgresEventStore) appendUnless(ctx context.Context, buildID, eventType string, data json.RawMessage, insert string) (int64, bool, error) {
	adapter, ok := s.queryDB.(*db.PgxAdapter)
	if !ok || adapter.Pool == nil {
		return 0, false, fmt.Errorf("event store: append once needs a pgx pool to hold the lock, got %T", s.queryDB)
	}
	tx, err := adapter.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, false, fmt.Errorf("event store: begin append once: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", buildID+"|"+eventType); err != nil {
		return 0, false, fmt.Errorf("event store: lock append once: %w", err)
	}
	var id int64
	err = tx.QueryRow(ctx, insert, buildID, eventType, data).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("event store: append once failed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, fmt.Errorf("event store: commit append once: %w", err)
	}
	return id, true, nil
}

// ListBuildsWithoutLiveTimeline returns the builds that started after since and
// whose deploy timeline never reached `live` completed. It reads every tenant:
// the caller is the platform's own timeline resumer.
func (s *PostgresEventStore) ListBuildsWithoutLiveTimeline(ctx context.Context, since time.Time) ([]string, error) {
	rows, err := s.queryDB.Query(ctx, `
		SELECT DISTINCT e.build_id
		FROM sse_events e
		WHERE e.event_type = 'build.started' AND e.created_at > $1
		  AND NOT EXISTS (
		      SELECT 1 FROM sse_events t
		      WHERE t.build_id = e.build_id AND t.event_type = 'deploy_timeline.live.completed')
		ORDER BY e.build_id
		LIMIT 500
	`, since)
	if err != nil {
		return nil, fmt.Errorf("event store: list builds without live timeline: %w", err)
	}
	defer rows.Close()

	var builds []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("event store: scan build id: %w", err)
		}
		builds = append(builds, id)
	}
	return builds, rows.Err()
}

// DeployFailure returns the reason and reason_code of the build's latest deploy failure: an
// event of events.DeployFailureEvents, or a build.failed whose reason_code is one of
// events.DeployRefusalReasons, the failure of a deploy the delivery outbox refused. Both are
// "" when none was recorded. The reason falls back to error, where events written before
// reason existed carry their text.
func (s *PostgresEventStore) DeployFailure(ctx context.Context, buildID string) (events.DeployFailure, error) {
	refusals := make([]string, 0, len(events.DeployRefusalReasons))
	for _, code := range events.DeployRefusalReasons {
		refusals = append(refusals, string(code))
	}
	rows, err := s.queryDB.Query(ctx,
		`SELECT COALESCE(data->>'reason', data->>'error', ''), COALESCE(data->>'reason_code', '') FROM sse_events
		WHERE build_id = $1 AND (event_type = ANY($2::text[])
			OR (event_type = 'build.failed' AND data->>'reason_code' = ANY($3::text[])))
		ORDER BY id DESC LIMIT 1`,
		buildID, events.DeployFailureEvents, refusals,
	)
	if err != nil {
		return events.DeployFailure{}, fmt.Errorf("event store: deploy failure: %w", err)
	}
	defer rows.Close()
	var failure events.DeployFailure
	if rows.Next() {
		if err := rows.Scan(&failure.Reason, &failure.Code); err != nil {
			return events.DeployFailure{}, fmt.Errorf("event store: scan deploy failure: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return events.DeployFailure{}, fmt.Errorf("event store: deploy failure rows: %w", err)
	}
	return failure, nil
}

// GetAfter returns all events for a build with ID greater than afterID, ordered by ID ascending.
// Returns an empty slice (not nil) when no events match.
func (s *PostgresEventStore) GetAfter(ctx context.Context, buildID string, afterID int64) ([]ports.SSEEvent, error) {
	rows, err := s.queryDB.Query(ctx,
		"SELECT id, build_id, event_type, data, created_at FROM sse_events WHERE build_id = $1 AND id > $2 ORDER BY id ASC LIMIT 1000",
		buildID, afterID,
	)
	if err != nil {
		return nil, fmt.Errorf("event store: get after failed: %w", err)
	}
	defer rows.Close()

	events := make([]ports.SSEEvent, 0)
	for rows.Next() {
		var ev ports.SSEEvent
		if err := rows.Scan(&ev.ID, &ev.BuildID, &ev.EventType, &ev.Data, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("event store: scan failed: %w", err)
		}
		events = append(events, ev)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("event store: rows error: %w", err)
	}

	return events, nil
}

// GetAfterForProject returns events for every build owned by
// (tenantID, projectName) whose id is greater than afterID, ordered by id ASC.
// Plan J-17 T2.3 — backs /api/v1/projects/{name}/builds/stream so the
// dashboard list page sees new builds + status transitions without polling.
//
// SECURITY: tenantID is enforced inside the SQL — this is the canonical
// authorization for project-level streaming and MUST NOT be relaxed.
// builds.project_id stores the project NAME (CLAUDE.md convention).
func (s *PostgresEventStore) GetAfterForProject(ctx context.Context, tenantID string, projectName string, afterID int64) ([]ports.SSEEvent, error) {
	rows, err := s.queryDB.Query(ctx, `
		SELECT se.id, se.build_id, se.event_type, se.data, se.created_at
		FROM sse_events se
		JOIN builds b ON b.id = se.build_id
		WHERE b.tenant_id = $1 AND b.project_id = $2 AND se.id > $3
		ORDER BY se.id ASC
		LIMIT 1000
	`, tenantID, projectName, afterID)
	if err != nil {
		return nil, fmt.Errorf("event store: get after for project failed: %w", err)
	}
	defer rows.Close()

	events := make([]ports.SSEEvent, 0)
	for rows.Next() {
		var ev ports.SSEEvent
		if err := rows.Scan(&ev.ID, &ev.BuildID, &ev.EventType, &ev.Data, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("event store: scan failed: %w", err)
		}
		events = append(events, ev)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("event store: rows error: %w", err)
	}

	return events, nil
}

// Prune deletes events older than the given duration and returns the total count of deleted rows.
// MOD-2: Deletes in batches of pruneBatchSize to prevent long-running locks and I/O spikes
// when pruning large backlogs (e.g., after pruner was down for days).
func (s *PostgresEventStore) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	threshold := time.Now().Add(-olderThan)
	var totalDeleted int64

	for {
		if ctx.Err() != nil {
			return totalDeleted, ctx.Err()
		}

		result, err := s.execDB.Exec(ctx,
			"DELETE FROM sse_events WHERE id IN (SELECT id FROM sse_events WHERE created_at < $1 LIMIT $2)",
			threshold, pruneBatchSize,
		)
		if err != nil {
			return totalDeleted, fmt.Errorf("event store: prune failed: %w", err)
		}

		totalDeleted += result.RowsAffected
		if result.RowsAffected < int64(pruneBatchSize) {
			break
		}
	}

	return totalDeleted, nil
}
