// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package teamshttp serves the membership endpoints under /api/v1/teams: who belongs
// to a team, and the invite and removal paths.
//
// Fourteenth family to leave the flat `routes` package (B-080, slice-34).
//
// `TeamMemberInfo` and `TeamUserInfo` turned out to be aliases re-exported from
// `internal/domain`, like three types in the previous slice; consumers now name
// the originals. Fourth slice running where the compiler surfaced an alias the
// fence could not see.
package teamshttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/api/internal/teams"

	"github.com/go-chi/chi/v5"

	auditctx "github.com/getloopscale/loop-runtime/api/internal/middleware/audit"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/policy"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// ports.ErrMemberNotFound is an alias for ports.ErrMemberNotFound (backward compatibility).

// Type aliases for backward compatibility -- canonical definitions are in domain/.
type (
	TeamMemberInfo = ports.TeamMemberInfo
	TeamUserInfo   = ports.TeamUserInfo
	TeamStore      = teams.TeamStore
)

// TeamHandler provides HTTP handlers for team member operations.
type TeamHandler struct {
	store TeamStore
	// invites, when set, takes the seat of every addition in the transaction
	// that writes it, and turns a request to add an address with no user into
	// an invite (loop-console#880). Without it such a request is USER_NOT_FOUND
	// and an addition takes no seat check (tests and a server with no database).
	invites teams.InviteStore
	// seats checks the plan's seat limit; upgradeURL goes in its 402.
	seats      teams.SeatCheck
	upgradeURL string
}

// InviteLifetime is how long an invite holds its seat and can be accepted.
const InviteLifetime = 7 * 24 * time.Hour

// NewTeamHandler creates a new TeamHandler.
func NewTeamHandler(store TeamStore) *TeamHandler {
	return &TeamHandler{store: store}
}

// WithInvites makes the handler invite an address that has no user yet, and
// take every seat through the invite store.
func (h *TeamHandler) WithInvites(invites teams.InviteStore) *TeamHandler {
	h.invites = invites
	return h
}

// WithSeatLimit holds additions and new invites to the plan's seat limit.
func (h *TeamHandler) WithSeatLimit(check teams.SeatCheck, upgradeURL string) *TeamHandler {
	h.seats, h.upgradeURL = check, upgradeURL
	return h
}

// normalizeEmail is the form an address is stored and compared in, by the
// engine and by loop-console: trimmed and lowercased.
func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// inviteEmail is the shape of an address an invite is written for, once
// normalized: a local part of the characters an address may carry, without
// leading, trailing or doubled dots, and an ASCII domain of dot-separated
// labels. An internationalized domain is written in its ASCII (punycode)
// form, the one a sign-in compares against. The table's CHECK is looser.
var inviteEmail = regexp.MustCompile("^[a-z0-9!#$%&'*+/=?^_`{|}~-]+(?:\\.[a-z0-9!#$%&'*+/=?^_`{|}~-]+)*@" +
	"(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$")

func validInviteEmail(email string) bool {
	return len(email) <= 320 && inviteEmail.MatchString(email)
}

// List handles GET /api/v1/teams/members.
// Returns all members of the authenticated tenant's team.
// Any team member can list.
func (h *TeamHandler) List(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	members, err := h.store.ListMembers(ctx, uc.TenantID)
	if err != nil {
		slog.Error("failed to list team members",
			"tenant_id", uc.TenantID,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	answer := map[string]interface{}{"members": members}
	if h.invites != nil {
		invites, err := h.invites.ListInvites(ctx, uc.TenantID)
		if err != nil {
			slog.Error("failed to list team invites", "tenant_id", uc.TenantID, "error", err.Error())
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
			return
		}
		answer["invites"] = invites
	}

	httpio.WriteJSON(w, http.StatusOK, answer)
}

// addMemberRequest is the JSON request body for POST /api/v1/teams/members.
// The member is named by username or by e-mail address: the console's Invite dialog
// asks for an address (loop-console#724), the CLI and the journeys send a username.
type addMemberRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Role     string `json:"role"`
}

// Add handles POST /api/v1/teams/members.
// Adds a user to the team. Only owner or admin can add members — enforced at
// registration by auth.RequireRole("admin").
func (h *TeamHandler) Add(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	var req addMemberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest)
		return
	}

	// Validate required fields
	req.Email = normalizeEmail(req.Email)
	if req.Username == "" && req.Email == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("username or email is required"))
		return
	}
	if req.Username != "" && req.Email != "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest.Wrap("name the person by username or by email, not both"))
		return
	}

	// B-059: declare the resource id for the audit row. member.removed and
	// member.role_changed already carry the username (it is in their URL);
	// member.added carried nothing, so the three could not be joined. A request
	// by e-mail address declares the username once the lookup finds it.
	auditctx.SetResourceID(ctx, req.Username)
	if req.Role == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("role is required"))
		return
	}

	// Validate role — SECURITY: "owner" cannot be assigned via API (privilege escalation).
	// Ownership is set only during bootstrap. R-01 fix.
	if !auth.IsKnownRole(req.Role) || req.Role == "owner" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest.Wrap("role must be one of: admin, member"))
		return
	}

	user, err := h.lookUpNewMember(ctx, req)
	if err != nil {
		slog.Error("failed to look up user", "username", req.Username, "error", err.Error())
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if user == nil && req.Username == "" && h.invites != nil {
		h.invite(ctx, w, uc, req)
		return
	}
	if user == nil {
		who := "user '" + req.Username + "'"
		if req.Username == "" {
			who = "no account with the e-mail address '" + req.Email + "'"
		}
		httpio.WriteLoopRuntimeError(w, &loopruntimeerrors.LoopRuntimeError{
			Code:    "USER_NOT_FOUND",
			Message: who + " not found: they must sign in to LoopScale once first",
		})
		return
	}
	if req.Username == "" {
		req.Username = user.Username
		auditctx.SetResourceID(ctx, req.Username)
	}

	if err := h.addMember(ctx, uc.TenantID, user, req.Role); err != nil {
		if h.writeSeatLimit(w, uc.TenantID, err) {
			return
		}
		slog.Error("failed to add team member",
			"tenant_id", uc.TenantID,
			"username", req.Username,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	httpio.WriteJSON(w, http.StatusCreated, map[string]interface{}{
		"username": req.Username,
		"role":     req.Role,
	})
}

// addMember adds the user. With the invite store, it takes the seat in the
// transaction of the write, and a pending invite to the user's address (found
// by the user's own address, whichever way the request named them) hands over
// its seat.
func (h *TeamHandler) addMember(ctx context.Context, tenantID string, user *ports.TeamUserInfo, role string) error {
	if h.invites == nil {
		return h.store.AddMember(ctx, tenantID, user.ID, role)
	}
	return h.invites.AddMemberTakingSeat(ctx, tenantID, user.ID, normalizeEmail(user.Email), role, h.seats)
}

// writeSeatLimit answers 402 when err is the plan's seat limit, and 503
// PLATFORM_DEGRADED when the limit could not be read, as the plan limit
// middleware does.
func (h *TeamHandler) writeSeatLimit(w http.ResponseWriter, tenantID string, err error) bool {
	var unreadable *loopruntimeerrors.LoopRuntimeError
	if errors.As(err, &unreadable) && unreadable.Code == loopruntimeerrors.ErrPlatformDegraded.Code {
		slog.Error("seat limit check failed; refusing the request", "tenant_id", tenantID, "error", err.Error())
		httpio.WriteLoopRuntimeError(w, unreadable)
		return true
	}
	var limit *teams.SeatLimitError
	if !errors.As(err, &limit) {
		return false
	}
	if encErr := policy.WritePlanLimitExceeded(w, limit.Result, h.upgradeURL); encErr != nil {
		slog.Error("write plan limit response", "tenant_id", tenantID, "error", encErr)
	}
	return true
}

// invite writes or refreshes the team's invite for an address with no user
// and answers 202: the person joins when they first sign in with that address
// verified (loop-console#880). A new invite takes a seat.
func (h *TeamHandler) invite(ctx context.Context, w http.ResponseWriter, uc *auth.UserContext, req addMemberRequest) {
	if !validInviteEmail(req.Email) {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest.Wrap("email must be one address, like name@example.com"))
		return
	}
	inv, err := h.invites.InviteMember(ctx, uc.TenantID, req.Email, req.Role, uc.UserID, time.Now().Add(InviteLifetime), h.seats)
	if err != nil {
		if h.writeSeatLimit(w, uc.TenantID, err) {
			return
		}
		if errors.Is(err, teams.ErrAlreadyMember) {
			httpio.WriteLoopRuntimeError(w, &loopruntimeerrors.LoopRuntimeError{
				Code:    "ALREADY_MEMBER",
				Message: "'" + req.Email + "' belongs to a member of this team: they signed in and joined",
			})
			return
		}
		slog.Error("failed to invite to the team", "tenant_id", uc.TenantID, "error", err.Error())
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	auditctx.SetResourceID(ctx, "invite:"+inv.ID)
	httpio.WriteJSON(w, http.StatusAccepted, map[string]interface{}{
		"status":     "invited",
		"invite_id":  inv.ID,
		"email":      inv.Email,
		"role":       inv.Role,
		"expires_at": inv.ExpiresAt,
	})
}

// RevokeInvite handles DELETE /api/v1/teams/invites/{inviteID}: the pending
// invite goes, and its seat with it. Admin or owner, gated at registration.
func (h *TeamHandler) RevokeInvite(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	if h.invites == nil {
		httpio.WriteLoopRuntimeError(w, &loopruntimeerrors.LoopRuntimeError{Code: "INVITE_NOT_FOUND", Message: "this server keeps no invites"})
		return
	}
	inviteID := chi.URLParam(r, "inviteID")
	auditctx.SetResourceID(ctx, "invite:"+inviteID)
	revoked, err := h.invites.RevokeInvite(ctx, uc.TenantID, inviteID)
	if err != nil {
		slog.Error("failed to revoke a team invite", "tenant_id", uc.TenantID, "invite_id", inviteID, "error", err.Error())
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if !revoked {
		httpio.WriteLoopRuntimeError(w, &loopruntimeerrors.LoopRuntimeError{Code: "INVITE_NOT_FOUND", Message: "no pending invite " + inviteID + " in this team"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// lookUpNewMember finds the user an add request names: by username when it has one, else by
// e-mail address. Not found → (nil, nil).
func (h *TeamHandler) lookUpNewMember(ctx context.Context, req addMemberRequest) (*ports.TeamUserInfo, error) {
	if req.Username != "" {
		return h.store.GetUserByUsername(ctx, req.Username)
	}
	return h.store.GetUserByEmail(ctx, req.Email)
}

// Remove handles DELETE /api/v1/teams/members/{username}.
// Removes a user from the team. Owner or admin can remove (admin cannot remove another admin).
func (h *TeamHandler) Remove(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	username := chi.URLParam(r, "username")
	if username == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("username is required"))
		return
	}

	// Look up target user (AUDIT-7: provider-agnostic — no "github-" assumption)
	targetUser, err := h.store.GetUserByUsername(ctx, username)
	if err != nil {
		slog.Error("failed to look up target user", "error", err.Error())
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if targetUser == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewLoopRuntimeError(
			"TEAM_MEMBER_NOT_FOUND",
			fmt.Sprintf("User %q is not a team member.", username)))
		return
	}
	targetUserID := targetUser.ID

	targetMember, err := h.store.GetMember(ctx, uc.TenantID, targetUserID)
	if err != nil {
		slog.Error("failed to get target member", "error", err.Error())
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	// AUDIT-6: fail fast with 404 when user exists but is not a team member.
	if targetMember == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewLoopRuntimeError(
			"TEAM_MEMBER_NOT_FOUND",
			fmt.Sprintf("User %q is not a team member.", username)))
		return
	}

	// Owner protection: cannot remove the owner
	if targetMember.Role == "owner" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden.Wrap("the team owner cannot be removed"))
		return
	}

	// Admin cannot remove another admin (only owner can)
	if uc.Role == "admin" && targetMember.Role == "admin" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden.Wrap("admins cannot remove other admins — only the owner can"))
		return
	}

	if err := h.store.RemoveMember(ctx, uc.TenantID, targetUserID); err != nil {
		slog.Error("failed to remove team member",
			"tenant_id", uc.TenantID,
			"username", username,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	httpio.WriteJSON(w, http.StatusOK, map[string]interface{}{
		"removed": username,
	})
}

// updateRoleRequest is the JSON request body for PATCH /api/v1/teams/members/{username}.
type updateRoleRequest struct {
	Role string `json:"role"`
}

// UpdateRole handles PATCH /api/v1/teams/members/{username}.
// Changes a member's role. Only the owner can change roles — enforced at
// registration by auth.RequireRole("owner"), the one role gate.
func (h *TeamHandler) UpdateRole(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	username := chi.URLParam(r, "username")
	if username == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("username is required"))
		return
	}

	role, perr := parseRoleRequest(r)
	if perr != nil {
		httpio.WriteLoopRuntimeError(w, perr)
		return
	}

	targetUserID, terr := h.resolveAndValidateTarget(ctx, uc.TenantID, username)
	if terr != nil {
		httpio.WriteLoopRuntimeError(w, terr)
		return
	}

	if err := h.store.UpdateMemberRole(ctx, uc.TenantID, targetUserID, role); err != nil {
		if errors.Is(err, ports.ErrMemberNotFound) {
			httpio.WriteLoopRuntimeError(w, &loopruntimeerrors.LoopRuntimeError{
				Code:    "MEMBER_NOT_FOUND",
				Message: "member '" + username + "' not found in this team",
			})
			return
		}
		slog.Error("failed to update member role",
			"tenant_id", uc.TenantID,
			"username", username,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	httpio.WriteJSON(w, http.StatusOK, map[string]interface{}{
		"username": username,
		"role":     role,
	})
}

// parseRoleRequest decodes the JSON body and validates the role enum.
// SECURITY: "owner" cannot be assigned via API (privilege escalation, R-01).
func parseRoleRequest(r *http.Request) (string, *loopruntimeerrors.LoopRuntimeError) {
	var req updateRoleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return "", loopruntimeerrors.ErrInvalidRequest
	}
	if !auth.IsKnownRole(req.Role) || req.Role == "owner" {
		return "", loopruntimeerrors.ErrInvalidRequest.Wrap("role must be one of: admin, member")
	}
	return req.Role, nil
}

// resolveAndValidateTarget looks up the target user by username (AUDIT-7:
// provider-agnostic) and enforces the owner-protection invariant (the
// owner's role cannot be changed).
func (h *TeamHandler) resolveAndValidateTarget(ctx context.Context, tenantID, username string) (string, *loopruntimeerrors.LoopRuntimeError) {
	targetUser, err := h.store.GetUserByUsername(ctx, username)
	if err != nil {
		slog.Error("failed to look up target user", "error", err.Error())
		return "", loopruntimeerrors.ErrInternalError
	}
	if targetUser == nil {
		return "", &loopruntimeerrors.LoopRuntimeError{
			Code:    "MEMBER_NOT_FOUND",
			Message: "member '" + username + "' not found in this team",
		}
	}
	targetMember, err := h.store.GetMember(ctx, tenantID, targetUser.ID)
	if err != nil {
		slog.Error("failed to get target member", "error", err.Error())
		return "", loopruntimeerrors.ErrInternalError
	}
	if targetMember != nil && targetMember.Role == "owner" {
		return "", loopruntimeerrors.ErrForbidden.Wrap("the team owner's role cannot be changed")
	}
	return targetUser.ID, nil
}
