// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/teams"
)

// The invites of a team (migration 000097, getloopscale/loop-console#880),
// on the request pool: row level security keeps each request to its tenant.
var _ teams.InviteStore = (*PostgresTeamStore)(nil)

func inviteInfo(id pgtype.UUID, email, role string, createdAt, expiresAt pgtype.Timestamptz, now time.Time) ports.TeamInviteInfo {
	return ports.TeamInviteInfo{
		ID:        uuid.UUID(id.Bytes).String(),
		Email:     email,
		Role:      role,
		InvitedAt: createdAt.Time.UTC().Format(time.RFC3339),
		ExpiresAt: expiresAt.Time.UTC().Format(time.RFC3339),
		Expired:   !expiresAt.Time.After(now),
	}
}

// seatTx runs fn in one transaction of the request pool that holds the team's
// seat lock, and commits it when fn succeeds. The seat count, the limit check
// and the write all happen under the lock, so two requests can never both take
// the last seat.
func (s *PostgresTeamStore) seatTx(ctx context.Context, tenantID string, fn func(generated.DBTX) error) error {
	adapter, ok := s.DB.(*db.PgxAdapter)
	if !ok || adapter.Pool == nil {
		// Seats are taken under a transaction or not at all: a handle that cannot
		// open one is a wiring bug, refused rather than left unenforced.
		return fmt.Errorf("team store: seats need a pgx pool, got DBTX %T", s.DB)
	}
	pgtx, err := adapter.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("team store: begin: %w", err)
	}
	defer func() { _ = pgtx.Rollback(ctx) }() // no-op after Commit
	tx := db.Generated(&db.PgxTxAdapter{Tx: pgtx})
	if err := generated.New().LockTeamSeats(ctx, tx, tenantID); err != nil {
		return fmt.Errorf("team store: lock the seats of tenant %s: %w", tenantID, err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := pgtx.Commit(ctx); err != nil {
		return fmt.Errorf("team store: commit: %w", err)
	}
	return nil
}

// takeSeat checks, under the seat lock, that the team may use one more seat.
func takeSeat(ctx context.Context, tx generated.DBTX, tenantID string, check teams.SeatCheck) error {
	if check == nil {
		return nil
	}
	inUse, err := generated.New().CountSeatsInUse(ctx, tx, tenantID)
	if err != nil {
		// As the plan limit middleware answers a count it cannot make: 503, retry.
		return &loopruntimeerrors.LoopRuntimeError{
			Code:    loopruntimeerrors.ErrPlatformDegraded.Code,
			Message: "seats cannot be counted right now; retry shortly",
			Cause:   fmt.Errorf("team store: count the seats of tenant %s: %w", tenantID, err),
		}
	}
	result, err := check(ctx, tenantID, int(inUse))
	if err != nil {
		return err
	}
	if !result.Allowed {
		return &teams.SeatLimitError{Result: result}
	}
	return nil
}

// lockPendingInvite locks the address's pending, unexpired invite and says
// whether there is one.
func lockPendingInvite(ctx context.Context, tx generated.DBTX, tenantID, email string) (bool, error) {
	ids, err := generated.New().LockPendingTeamInvite(ctx, tx, generated.LockPendingTeamInviteParams{TenantID: tenantID, Email: email})
	if err != nil {
		return false, fmt.Errorf("team store: lock the invite: %w", err)
	}
	return len(ids) > 0, nil
}

// InviteMember writes or refreshes the tenant's pending invite for email. A
// new invite takes a seat; a refresh keeps the one it holds. An address that
// became a member's while the request ran (loop-console accepted its invite)
// is teams.ErrAlreadyMember.
func (s *PostgresTeamStore) InviteMember(ctx context.Context, tenantID, email, role, invitedBy string, expiresAt time.Time, check teams.SeatCheck) (ports.TeamInviteInfo, error) {
	var info ports.TeamInviteInfo
	err := s.seatTx(ctx, tenantID, func(tx generated.DBTX) error {
		q := generated.New()
		holds, err := lockPendingInvite(ctx, tx, tenantID, email)
		if err != nil {
			return err
		}
		if !holds {
			member, err := q.IsTenantMemberByEmail(ctx, tx, generated.IsTenantMemberByEmailParams{TenantID: tenantID, Email: email})
			if err != nil {
				return fmt.Errorf("team store: look up the address among members: %w", err)
			}
			if member {
				return teams.ErrAlreadyMember
			}
			if err := takeSeat(ctx, tx, tenantID, check); err != nil {
				return err
			}
		}
		row, err := q.UpsertTeamInvite(ctx, tx, generated.UpsertTeamInviteParams{
			TenantID:  tenantID,
			Email:     email,
			Role:      role,
			InvitedBy: invitedBy,
			ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
		})
		if err != nil {
			return fmt.Errorf("team store: invite to tenant %s: %w", tenantID, err)
		}
		info = inviteInfo(row.ID, row.Email, row.Role, row.CreatedAt, row.ExpiresAt, time.Now())
		return nil
	})
	return info, err
}

// AddMemberTakingSeat adds a user to the tenant: a member already changes
// nothing, a pending invite to their address hands over its seat and goes,
// and anyone else takes a new seat.
func (s *PostgresTeamStore) AddMemberTakingSeat(ctx context.Context, tenantID, userID, email, role string, check teams.SeatCheck) error {
	return s.seatTx(ctx, tenantID, func(tx generated.DBTX) error {
		q := generated.New()
		member, err := q.IsTenantMember(ctx, tx, generated.IsTenantMemberParams{TenantID: tenantID, UserID: userID})
		if err != nil {
			return fmt.Errorf("team store: look up the member: %w", err)
		}
		if member {
			return nil
		}
		holds := false
		if email != "" {
			if holds, err = lockPendingInvite(ctx, tx, tenantID, email); err != nil {
				return err
			}
		}
		if !holds {
			if err := takeSeat(ctx, tx, tenantID, check); err != nil {
				return err
			}
		}
		if err := q.AddTenantMember(ctx, tx, generated.AddTenantMemberParams{TenantID: tenantID, UserID: userID, Role: role}); err != nil {
			return fmt.Errorf("team store: add member to tenant %s: %w", tenantID, err)
		}
		if email != "" {
			if err := q.DeletePendingTeamInviteByEmail(ctx, tx, generated.DeletePendingTeamInviteByEmailParams{TenantID: tenantID, Email: email}); err != nil {
				return fmt.Errorf("team store: drop the invite of a member of tenant %s: %w", tenantID, err)
			}
		}
		return nil
	})
}

// ListInvites returns the tenant's pending invites, expired ones included.
func (s *PostgresTeamStore) ListInvites(ctx context.Context, tenantID string) ([]ports.TeamInviteInfo, error) {
	rows, err := generated.New().ListPendingTeamInvites(ctx, db.Generated(s.DB), tenantID)
	if err != nil {
		return nil, fmt.Errorf("team store: list invites of tenant %s: %w", tenantID, err)
	}
	now := time.Now()
	invites := make([]ports.TeamInviteInfo, 0, len(rows))
	for _, r := range rows {
		invites = append(invites, inviteInfo(r.ID, r.Email, r.Role, r.CreatedAt, r.ExpiresAt, now))
	}
	return invites, nil
}

// RevokeInvite deletes a pending invite of the tenant. An id that is not a
// UUID names no invite.
func (s *PostgresTeamStore) RevokeInvite(ctx context.Context, tenantID, inviteID string) (bool, error) {
	id, err := uuid.Parse(inviteID)
	if err != nil {
		return false, nil
	}
	n, err := generated.New().DeleteTeamInvite(ctx, db.Generated(s.DB), generated.DeleteTeamInviteParams{
		TenantID: tenantID,
		ID:       pgtype.UUID{Bytes: id, Valid: true},
	})
	if err != nil {
		return false, fmt.Errorf("team store: revoke invite %s of tenant %s: %w", inviteID, tenantID, err)
	}
	return n > 0, nil
}
