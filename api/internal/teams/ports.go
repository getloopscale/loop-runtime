// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package teams is the team-membership feature: who belongs to a tenant and in
// which role. Its handlers live in teamshttp; the membership records themselves
// are persisted by the shared db/store.
package teams

import (
	"context"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// TeamStore abstracts team member persistence (DIP).
type TeamStore interface {
	ListMembers(ctx context.Context, tenantID string) ([]ports.TeamMemberInfo, error)
	AddMember(ctx context.Context, tenantID, userID, role string) error
	RemoveMember(ctx context.Context, tenantID, userID string) error
	UpdateMemberRole(ctx context.Context, tenantID, userID, newRole string) error
	GetMember(ctx context.Context, tenantID, userID string) (*ports.TeamMemberInfo, error)
	GetUserByUsername(ctx context.Context, username string) (*ports.TeamUserInfo, error)
	// GetUserByEmail finds a user by e-mail address, ignoring case. Not found → (nil, nil).
	GetUserByEmail(ctx context.Context, email string) (*ports.TeamUserInfo, error)
	// GetUsernameByID returns the user's display-friendly username for the given
	// opaque user_id. AUDIT-10: lets `loopscale whoami` show a meaningful identity
	// even when the token has no email claim (OAuth2 client_credentials).
	// Returns empty string if user not found.
	GetUsernameByID(ctx context.Context, userID string) (string, error)
}

// InviteStore keeps the invites of a team for addresses with no user yet
// (getloopscale/loop-console#880). loop-console accepts them when the invitee
// first signs in with that address verified.
type InviteStore interface {
	// InviteMember writes the tenant's pending invite for email, or refreshes
	// the one it has (role, inviter, expiry). email is already normalized.
	InviteMember(ctx context.Context, tenantID, email, role, invitedBy string, expiresAt time.Time) (ports.TeamInviteInfo, error)
	// ListInvites returns the tenant's pending invites, expired ones included.
	ListInvites(ctx context.Context, tenantID string) ([]ports.TeamInviteInfo, error)
	// RevokeInvite deletes a pending invite. false when the tenant has no
	// pending invite with that id.
	RevokeInvite(ctx context.Context, tenantID, inviteID string) (bool, error)
	// ForgetInvite deletes the pending invite for email, if any: the person was
	// added directly and no longer needs the seat it held.
	ForgetInvite(ctx context.Context, tenantID, email string) error
}
