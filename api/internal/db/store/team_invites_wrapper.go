// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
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

// InviteMember writes or refreshes the tenant's pending invite for email.
func (s *PostgresTeamStore) InviteMember(ctx context.Context, tenantID, email, role, invitedBy string, expiresAt time.Time) (ports.TeamInviteInfo, error) {
	row, err := generated.New().UpsertTeamInvite(ctx, db.Generated(s.DB), generated.UpsertTeamInviteParams{
		TenantID:  tenantID,
		Email:     email,
		Role:      role,
		InvitedBy: invitedBy,
		ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
	})
	if err != nil {
		return ports.TeamInviteInfo{}, fmt.Errorf("team store: invite to tenant %s: %w", tenantID, err)
	}
	return inviteInfo(row.ID, row.Email, row.Role, row.CreatedAt, row.ExpiresAt, time.Now()), nil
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

// ForgetInvite deletes the tenant's pending invite for email, if any.
func (s *PostgresTeamStore) ForgetInvite(ctx context.Context, tenantID, email string) error {
	if err := generated.New().DeletePendingTeamInviteByEmail(ctx, db.Generated(s.DB), generated.DeletePendingTeamInviteByEmailParams{
		TenantID: tenantID,
		Email:    email,
	}); err != nil {
		return fmt.Errorf("team store: forget the invite of a member of tenant %s: %w", tenantID, err)
	}
	return nil
}
