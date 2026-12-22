// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package teams is the team-membership feature: who belongs to a tenant and in
// which role. Its handlers live in teamshttp; the membership records themselves
// are persisted by the shared db/store.
package teams

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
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

// SeatCheck answers whether a team using inUse seats may take one more, by its
// plan's seat limit (enforcement.PlanLimiter). nil checks nothing.
type SeatCheck func(ctx context.Context, tenantID string, inUse int) (enforcement.LimitResult, error)

// SeatLimitError refuses an operation that needs a seat the plan does not have.
type SeatLimitError struct {
	Result enforcement.LimitResult
}

func (e *SeatLimitError) Error() string {
	return fmt.Sprintf("team %s: %d of %d seats in use", e.Result.Metric, e.Result.Current, e.Result.Limit)
}

// ErrAlreadyMember refuses an invite to an address that belongs to a member of
// the team: the person signed in and joined while the request ran.
var ErrAlreadyMember = errors.New("the address belongs to a member of the team")

// InviteStore keeps the invites of a team for addresses with no user yet
// (getloopscale/loop-console#880), and takes seats for them and for members in
// the same transaction as the write, serialized per team: a seat is either a
// member or a pending, unexpired invite. loop-console accepts an invite when
// the invitee first signs in with that address verified.
type InviteStore interface {
	// InviteMember writes the tenant's pending invite for email, or refreshes
	// the one it has (role, inviter, expiry). A new invite takes a seat, checked
	// by check; a refresh keeps the seat it holds. email is already normalized.
	InviteMember(ctx context.Context, tenantID, email, role, invitedBy string, expiresAt time.Time, check SeatCheck) (ports.TeamInviteInfo, error)
	// AddMemberTakingSeat adds userID to the tenant. A user who is already a
	// member changes nothing; one whose address (email, normalized) holds a
	// pending invite takes the invite's seat and the invite goes; anyone else
	// takes a new seat, checked by check.
	AddMemberTakingSeat(ctx context.Context, tenantID, userID, email, role string, check SeatCheck) error
	// ListInvites returns the tenant's pending invites, expired ones included.
	ListInvites(ctx context.Context, tenantID string) ([]ports.TeamInviteInfo, error)
	// RevokeInvite deletes a pending invite. false when the tenant has no
	// pending invite with that id.
	RevokeInvite(ctx context.Context, tenantID, inviteID string) (bool, error)
}
