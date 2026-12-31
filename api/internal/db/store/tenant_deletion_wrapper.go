// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbconv"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// TenantDeletionStoreSqlc is the sqlc-backed soft-delete lifecycle store
// (MEET-052): request deletion, cancel within the grace window, read the
// pending record, and write the permanent tombstone once deletion completes.
//
// # Why this file was written twice
//
// The type was created on 2026-05-29 by the sqlc pilot, which deleted the legacy
// `PostgresTenantDeletionStore` in the same commit — and never assigned the new
// one to `server.Config.TenantDeletionStore`. Nothing referenced it, so on
// 2026-06-16 a code-quality pass correctly identified it as dead and removed it,
// leaving its doc comments behind over no code at all.
//
// The consequence was not cosmetic. `DELETE /api/v1/tenants/{id}`,
// `POST /api/v1/tenants/{id}/restore` (and a bulk-delete route since removed) were
// guarded by `if cfg.TenantDeletionStore != nil`, so none of them was ever
// registered in any deployment — while the dashboard's account-deletion screen
// called the first one for real, and two rounds of client-side bug fixes were
// spent on a request that could not arrive (B-117).
//
// The dead-code detector was right about the code and wrong about the world: it
// measured reachability from the source, and what needed this type was a route
// the source never registered.
type TenantDeletionStoreSqlc struct {
	q    *generated.Queries
	pool db.DBTX
}

// NewTenantDeletionStoreSqlc constructs the soft-delete lifecycle store.
//
// `pool` MUST implement db.SqlcBridge (PgxAdapter does). A fake that does not
// panics at query time rather than at construction — same contract as every
// sibling store in this package, kept deliberately so the failure mode is
// uniform across them.
func NewTenantDeletionStoreSqlc(pool db.DBTX) *TenantDeletionStoreSqlc {
	return &TenantDeletionStoreSqlc{q: generated.New(), pool: pool}
}

// Compile-time proof that the adapter still satisfies the port it exists for.
// This is the assertion whose absence let the type be deleted as an orphan: it
// fails the moment the implementation stops existing, instead of the file
// quietly decaying into a paragraph about nothing.
var _ ports.TenantDeletionStore = (*TenantDeletionStoreSqlc)(nil)

func (s *TenantDeletionStoreSqlc) gen() generated.DBTX {
	return db.Generated(s.pool)
}

// RequestDeletion inserts a pending deletion record.
//
// Idempotent by contract: when the tenant already has a pending deletion the
// insert is a no-op (ON CONFLICT DO NOTHING) and the EXISTING record is
// returned, preserving the original requested_at/requested_by. That matters —
// a second delete request must not silently reset the grace window and buy the
// tenant another N days.
func (s *TenantDeletionStoreSqlc) RequestDeletion(
	ctx context.Context, input ports.DeletionRequest,
) (*ports.DeletionRecord, error) {
	err := s.q.InsertPendingDeletion(ctx, s.gen(), generated.InsertPendingDeletionParams{
		TenantID:    input.TenantID,
		RequestedBy: input.RequestedBy,
		Reason:      input.Reason,
		GraceUntil:  dbconv.TimePtrToTimestamptz(input.GraceUntil),
		Force:       input.Force,
		// The identity of the user who asked, kept past the purge (#2030).
		RequestedByUserID: dbconv.StringEmptyToNilPtr(input.RequestedByUserID),
	})
	if err != nil {
		return nil, fmt.Errorf("tenant deletion store: request deletion for %s: %w", input.TenantID, err)
	}
	// Read back rather than synthesising the record from the input: on the
	// conflict path the stored row is the FIRST request, and returning the input
	// would report a grace window that is not the one being enforced.
	return s.GetPendingDeletion(ctx, input.TenantID)
}

// CancelDeletion removes the pending deletion record while it can still be restored: its
// grace period has not ended, by the database's clock, and no worker claimed it. The
// condition is part of the DELETE, so a restore and a worker's claim never both take
// effect (#874). It reports whether it removed one.
func (s *TenantDeletionStoreSqlc) CancelDeletion(ctx context.Context, tenantID string) (bool, error) {
	n, err := s.q.CancelPendingDeletion(ctx, s.gen(), tenantID)
	if err != nil {
		return false, fmt.Errorf("tenant deletion store: cancel deletion for %s: %w", tenantID, err)
	}
	return n > 0, nil
}

// GetPendingDeletion returns the pending deletion record, or nil when the tenant
// has none.
//
// "No pending deletion" is a legitimate answer, not a failure, so `no rows` maps
// to (nil, nil). Any other error propagates — a database that cannot answer is
// NOT the same as a tenant that is not being deleted, and collapsing the two
// would let an outage read as "nothing is pending".
func (s *TenantDeletionStoreSqlc) GetPendingDeletion(
	ctx context.Context, tenantID string,
) (*ports.DeletionRecord, error) {
	row, err := s.q.GetPendingDeletion(ctx, s.gen(), tenantID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("tenant deletion store: get pending deletion for %s: %w", tenantID, err)
	}
	return pendingRowToRecord(row), nil
}

// pendingRowToRecord maps a pending deletion row to its record.
func pendingRowToRecord(row generated.GetPendingDeletionRow) *ports.DeletionRecord {
	rec := deletionRowToRecord(
		row.TenantID, row.RequestedAt.Time, row.RequestedBy, row.Reason,
		timestamptzToTimePtr(row.GraceUntil), row.Force, int(row.AttemptCount),
	)
	rec.State = row.State
	rec.StartedAt = timestamptzToTimePtr(row.StartedAt)
	// A blocker is recorded with its kind and code since migration 000130 (#2002); a message
	// from before it has neither and is not shown, since it may carry an internal error.
	if row.LastErrorKind != nil && row.LastErrorCode != nil && row.LastError != nil && row.LastErrorAt.Valid {
		rec.Blocker = &ports.TenantDeletionBlocker{
			Kind: *row.LastErrorKind, Code: *row.LastErrorCode, Message: *row.LastError, At: row.LastErrorAt.Time,
		}
	}
	return &rec
}

// GetTombstone returns the tombstone of a deleted tenant, or nil when it has none.
func (s *TenantDeletionStoreSqlc) GetTombstone(ctx context.Context, tenantID string) (*ports.TenantTombstone, error) {
	row, err := s.q.GetTenantTombstone(ctx, s.gen(), tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tenant deletion store: get the tombstone of %s: %w", tenantID, err)
	}
	tomb := &ports.TenantTombstone{TenantID: row.TenantID, DeletedAt: row.DeletedAt.Time, Reason: row.Reason}
	if row.RequestedByUserID != nil {
		tomb.RequestedByUserID = *row.RequestedByUserID
	}
	return tomb, nil
}

// CountProjects returns how many projects the tenant still has.
func (s *TenantDeletionStoreSqlc) CountProjects(ctx context.Context, tenantID string) (int64, error) {
	n, err := s.q.CountTenantProjects(ctx, s.gen(), tenantID)
	if err != nil {
		return 0, fmt.Errorf("tenant deletion store: count the projects of %s: %w", tenantID, err)
	}
	return n, nil
}

// timestamptzToTimePtr maps an SQL timestamp to a domain pointer.
//
// INVALID becomes nil, never the zero time: a tenant with no grace deadline and
// a tenant whose deadline is the year zero are different facts, and the caller
// decides differently on each.
func timestamptzToTimePtr(ts pgtype.Timestamptz) *time.Time {
	if !ts.Valid {
		return nil
	}
	t := ts.Time
	return &t
}

// deletionRowToRecord builds the domain record from already-converted values.
//
// It takes scalars rather than the generated row type so the conversion can be
// tested without constructing sqlc internals — the mapping is the part that has
// a nil case worth pinning, and the part an adapter like this usually gets wrong.
func deletionRowToRecord(
	tenantID string, requestedAt time.Time, requestedBy, reason string,
	graceUntil *time.Time, force bool, attemptCount int,
) ports.DeletionRecord {
	return ports.DeletionRecord{
		TenantID:     tenantID,
		RequestedAt:  requestedAt,
		RequestedBy:  requestedBy,
		Reason:       reason,
		GraceUntil:   graceUntil,
		Force:        force,
		AttemptCount: attemptCount,
	}
}

// TenantDeletionSchedulerSqlc records a team's deletion request against its Account's billing
// (#2002). It must run on the worker's pool: the request's tenant scope sees neither the
// Account's other teams nor a subscription opened under one of them.
type TenantDeletionSchedulerSqlc struct {
	q    *generated.Queries
	pool db.DBTX
}

// NewTenantDeletionSchedulerSqlc builds the scheduler on the worker's pool.
func NewTenantDeletionSchedulerSqlc(crossTenant db.DBTX) *TenantDeletionSchedulerSqlc {
	return &TenantDeletionSchedulerSqlc{q: generated.New(), pool: crossTenant}
}

var _ ports.TenantDeletionScheduler = (*TenantDeletionSchedulerSqlc)(nil)

// ScheduleDeletion records the request under a lock on the team's Account, held from the
// check of the Account's billing to the insert: of two teams of one Account deleted at once,
// the second reads the first's request. A request already recorded is returned as it is.
func (s *TenantDeletionSchedulerSqlc) ScheduleDeletion(ctx context.Context, in ports.DeletionRequest) (*ports.DeletionRecord, error) {
	adapter, ok := s.pool.(*db.PgxAdapter)
	if !ok || adapter.Pool == nil {
		return nil, fmt.Errorf("tenant deletion scheduler: needs a pgx pool to lock the Account, got DBTX %T", s.pool)
	}
	pgtx, err := adapter.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("tenant deletion scheduler: begin for %s: %w", in.TenantID, err)
	}
	defer func() { _ = pgtx.Rollback(ctx) }() // no-op after a successful Commit
	tx := db.Generated(&db.PgxTxAdapter{Tx: pgtx})

	account, err := s.q.GetTenantAccountID(ctx, tx, in.TenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion scheduler: read the Account of %s: %w", in.TenantID, err)
	}
	if err := s.q.LockAccountForTenantDeletion(ctx, tx, account); err != nil {
		return nil, fmt.Errorf("tenant deletion scheduler: lock Account %s: %w", account, err)
	}
	if row, err := s.q.GetPendingDeletion(ctx, tx, in.TenantID); err == nil {
		return pendingRowToRecord(row), nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("tenant deletion scheduler: read the request of %s: %w", in.TenantID, err)
	}
	last, err := s.q.IsLastTeamOfLiveSubscription(ctx, tx, in.TenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion scheduler: read the subscription of %s: %w", in.TenantID, err)
	}
	if last {
		return nil, fmt.Errorf("tenant deletion scheduler: %s: %w", in.TenantID, ports.ErrLastTeamOfLiveSubscription)
	}
	if err := s.q.InsertPendingDeletion(ctx, tx, generated.InsertPendingDeletionParams{
		TenantID: in.TenantID, RequestedBy: in.RequestedBy, Reason: in.Reason,
		GraceUntil: dbconv.TimePtrToTimestamptz(in.GraceUntil), Force: in.Force,
		RequestedByUserID: dbconv.StringEmptyToNilPtr(in.RequestedByUserID),
	}); err != nil {
		return nil, fmt.Errorf("tenant deletion scheduler: record the request of %s: %w", in.TenantID, err)
	}
	row, err := s.q.GetPendingDeletion(ctx, tx, in.TenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion scheduler: read back the request of %s: %w", in.TenantID, err)
	}
	if err := pgtx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("tenant deletion scheduler: commit the request of %s: %w", in.TenantID, err)
	}
	return pendingRowToRecord(row), nil
}
