// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package tenantshttp serves `/api/v1/tenants` — the team-facing surface, including
// the deletion request and its cancellation window.
//
// Second family to leave the flat `routes` package (B-041 slice-8), and the more
// informative of the two: unlike `version` it uses the shared transport, so it
// is the first family to declare a permitted edge to a leaf. Splitting it also
// surfaced three requirements the first family could not — see B-080.
package tenantshttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/httpio"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	auditctx "github.com/getloopscale/loop-runtime/api/internal/middleware/audit"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// Type aliases for backward compatibility -- canonical definitions are in domain/.
type (
	TenantDeletionStore = ports.TenantDeletionStore
	DeletionRequest     = ports.DeletionRequest
	DeletionRecord      = ports.DeletionRecord
)

// TenantDeletionResponse is the 202 response for DELETE /api/v1/tenants/:id.
type TenantDeletionResponse struct {
	TenantID    string     `json:"id"`
	Status      string     `json:"status"` // "pending_deletion"
	RequestedAt time.Time  `json:"requested_at"`
	GraceUntil  *time.Time `json:"grace_until,omitempty"`
	Message     string     `json:"message"`
}

// TenantHandler handles tenant lifecycle operations.
type TenantHandler struct {
	deletionStore TenantDeletionStore
	// isAdminKey reports whether an X-Admin-Key value is the platform-admin
	// key (auth.Authenticator.ValidateAdminAPIKey in production).
	isAdminKey func(string) bool
	logger     *slog.Logger
	// gracePeriod is how long a team owner's deletion request can be restored before the
	// tenant deletion worker carries it out (#874).
	gracePeriod time.Duration
	// scheduler records a deletion request against the Account's billing (#2002). Without it
	// no deletion is scheduled.
	scheduler ports.TenantDeletionScheduler
	// members reads a user's memberships for GET /deletion, which authorizes against the team
	// in its path: that team may be gone, so its route does not resolve the caller's team
	// (#2030). Without it the caller's resolved team is the membership.
	members auth.MembershipStore
}

// LastTeamHasLiveSubscriptionCode is the code of the refusal to delete the last team of an
// Account whose subscription still bills. It is a stability contract with the CLI and the
// dashboard.
const LastTeamHasLiveSubscriptionCode = "LAST_TEAM_HAS_LIVE_SUBSCRIPTION"

// WithScheduler gives the handler what records a deletion request against the Account's
// billing (#2002).
func (h *TenantHandler) WithScheduler(s ports.TenantDeletionScheduler) *TenantHandler {
	h.scheduler = s
	return h
}

// WithMembers gives GET /deletion the memberships it authorizes the caller by (#2030).
func (h *TenantHandler) WithMembers(m auth.MembershipStore) *TenantHandler {
	h.members = m
	return h
}

// TenantDeletedCode is the code of GET /deletion's answer to the user who asked for the deletion
// of a team the purge removed (#2030). It is a stability contract with the CLI and the dashboard.
const TenantDeletedCode = "TENANT_DELETED"

// NewTenantHandler creates a new handler for tenant lifecycle operations.
func NewTenantHandler(store TenantDeletionStore, logger *slog.Logger, isAdminKey func(string) bool, gracePeriod time.Duration) *TenantHandler {
	if isAdminKey == nil {
		panic("tenants: NewTenantHandler requires the admin-key check")
	}
	if gracePeriod <= 0 {
		panic(fmt.Sprintf("tenants: NewTenantHandler requires a positive grace period, got %v", gracePeriod))
	}
	return &TenantHandler{
		deletionStore: store,
		logger:        logger,
		isAdminKey:    isAdminKey,
		gracePeriod:   gracePeriod,
	}
}

// Delete handles DELETE /api/v1/tenants/:id — soft-delete with grace period.
// MEET-052: API writes intent to PG, returns 202. Idempotent (second call returns same record).
func (h *TenantHandler) Delete(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	tenantID := chi.URLParam(r, "id")
	if tenantID == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("tenant ID is required"))
		return
	}

	// B-059: declare the resource id for the audit row. `extractResourceID`
	// does not know the `tenants` collection, so tenant.deleted and
	// tenant.restored — the most destructive operations the product has —
	// recorded an empty resource_id.
	auditctx.SetResourceID(ctx, tenantID)

	// MEET-052 IDOR protection: non-admin callers can only delete their own tenant.
	// T0.2 of deep-review-remediation-plan (closes find_sec_001 CRITICAL):
	// previously used `r.Header.Get("X-Admin-Key") != ""` which checked only
	// header presence — any authenticated user could spoof. Now validates the
	// key value against AdminAPIKey via constant-time compare.
	isAdmin := h.isAdminKey(r.Header.Get("X-Admin-Key"))
	if !isAdmin && uc.TenantID != tenantID {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden)
		return
	}

	// Non-admin callers must be owners
	if !isAdmin && uc.Role != "owner" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden)
		return
	}
	ctx = actOnTenant(ctx, tenantID)

	force := r.URL.Query().Get("force") == "true"
	if force && !isAdmin {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden)
		return
	}

	// The grace period of the platform for a request, none for force.
	var graceUntil *time.Time
	if !force {
		t := time.Now().Add(h.gracePeriod)
		graceUntil = &t
	}

	reason := "user_request"
	if isAdmin {
		reason = "admin_evict"
	}

	// The last team of an Account whose Stripe subscription still bills, and will go on, cannot
	// be purged without dropping the record of a subscription that keeps charging (#2002): the
	// owner learns it now, before the grace period starts, and not after the team's apps are
	// gone. A subscription cancelled at the end of its period is accepted: the purge waits for
	// it to end. The scheduler reads the Account's billing and records the request under one
	// lock on the Account, and the check fails closed.
	if h.scheduler == nil {
		h.logger.Error("tenant deletion refused: the handler has no deletion scheduler", "tenant", tenantID)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrPlatformDegraded.Wrap(
			"the team's billing could not be read; retry or contact support"))
		return
	}
	record, err := h.scheduler.ScheduleDeletion(ctx, DeletionRequest{
		TenantID:    tenantID,
		RequestedBy: uc.Email,
		// The identity of the user who asked, which the tombstone keeps (#2030). An operator's
		// admin key names no user.
		RequestedByUserID: requesterUserID(isAdmin, uc),
		Reason:            reason,
		GraceUntil:        graceUntil,
		Force:             force,
	})
	if errors.Is(err, ports.ErrLastTeamOfLiveSubscription) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": LastTeamHasLiveSubscriptionCode,
			"message": "This is the last team of your account, and the account's subscription is still active. " +
				"To delete it, first cancel the subscription under Settings > Billing > Manage billing, then delete the team again. " +
				"The team is removed once the subscription ends with its billing period.",
			"tenant_id": tenantID,
		})
		return
	}
	if err != nil {
		h.logger.Error("tenant deletion refused: the request could not be recorded", "tenant", tenantID, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrPlatformDegraded.Wrap(
			"the team's billing could not be read; retry or contact support"))
		return
	}

	msg := "Team scheduled for deletion"
	if record.GraceUntil != nil {
		msg = fmt.Sprintf("Team scheduled for deletion. You can restore it until %s with POST /api/v1/tenants/%s/restore",
			record.GraceUntil.UTC().Format(time.RFC3339), record.TenantID)
	}
	if force {
		msg = "Team deletion initiated (force mode, no grace period)"
	}

	resp := TenantDeletionResponse{
		TenantID:    record.TenantID,
		Status:      "pending_deletion",
		RequestedAt: record.RequestedAt,
		GraceUntil:  record.GraceUntil,
		Message:     msg,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(resp)
}

// Restore handles POST /api/v1/tenants/:id/restore — cancel pending deletion.
// MEET-052: Returns 200 if restored, 410 if grace expired, 404 if no pending deletion.
func (h *TenantHandler) Restore(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	tenantID := chi.URLParam(r, "id")
	if tenantID == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("tenant ID is required"))
		return
	}

	// B-059: declare the resource id for the audit row. `extractResourceID`
	// does not know the `tenants` collection, so tenant.deleted and
	// tenant.restored — the most destructive operations the product has —
	// recorded an empty resource_id.
	auditctx.SetResourceID(ctx, tenantID)

	// IDOR protection
	// T0.2 of deep-review-remediation-plan (closes find_sec_001 CRITICAL):
	// validates key value, not header presence.
	isAdmin := h.isAdminKey(r.Header.Get("X-Admin-Key"))
	if !isAdmin && uc.TenantID != tenantID {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden)
		return
	}
	ctx = actOnTenant(ctx, tenantID)

	// Check if pending deletion exists
	record, err := h.deletionStore.GetPendingDeletion(ctx, tenantID)
	if err != nil {
		h.logger.Error("failed to check pending deletion", "tenant", tenantID, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if record == nil {
		httpio.WriteErrorJSON(w, http.StatusNotFound, "NO_PENDING_DELETION",
			"No pending deletion found for this team")
		return
	}

	// The cancel is conditional in the database: it removes the request only while the
	// grace period runs and no worker claimed it, so a restore never races a purge (#874).
	restored, err := h.deletionStore.CancelDeletion(ctx, tenantID)
	if err != nil {
		h.logger.Error("failed to cancel deletion", "tenant", tenantID, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if !restored {
		httpio.WriteErrorJSON(w, http.StatusGone, "GRACE_PERIOD_EXPIRED",
			"The grace period has expired. Team deletion is in progress and cannot be cancelled.")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"id":      tenantID,
		"status":  "active",
		"message": "Team deletion cancelled. Your team is active again.",
	})
}

// actOnTenant scopes the deletion store's work to the tenant the caller was
// just authorized to act on. For an owner that is the caller's own tenant; an
// operator holding the admin key acts on another one. The store runs on the
// request pool, whose tenant tables are fail-closed under Row Level Security
// and scoped to the caller — so without this the admin's write was refused and
// the pending deletion it meant to restore was never found.
func actOnTenant(ctx context.Context, tenantID string) context.Context {
	return dbtx.WithTenantScope(ctx, tenantID)
}

// TenantDeletionStatus is the answer of GET /api/v1/tenants/{id}/deletion.
type TenantDeletionStatus struct {
	TenantID string `json:"id"`
	// Status is pending_deletion while the request can be restored, deleting once the
	// worker took it, and deleted once the tenant is gone.
	Status            string     `json:"status"`
	RequestedAt       *time.Time `json:"requested_at,omitempty"`
	GraceUntil        *time.Time `json:"grace_until,omitempty"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	ProjectsRemaining int64      `json:"projects_remaining"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
	// LastError is the failure the last attempt stopped at, retried with backoff; some name
	// what the owner must do (#2002).
	LastError *ports.TenantDeletionBlocker `json:"last_error,omitempty"`
	// WaitingFor is what the deletion waits for, which ends on its own.
	WaitingFor *ports.TenantDeletionBlocker `json:"waiting_for,omitempty"`
}

// The values of TenantDeletionStatus.Status.
const (
	DeletionStatusPending  = "pending_deletion"
	DeletionStatusDeleting = "deleting"
	DeletionStatusDeleted  = "deleted"
)

// Deletion handles GET /api/v1/tenants/:id/deletion: where the tenant's deletion is (#874).
// 404 NO_DELETION when the tenant has neither a deletion request nor a tombstone.
//
// The caller is authorized against the team in the path, which may be gone: the purge removes
// the team and every membership (#2030). A member reads the deletion. The user who asked for the
// deletion of a team that is gone gets 410 TENANT_DELETED. Anyone else gets the refusal of a team
// they do not belong to, whether the team exists, is gone or never existed.
func (h *TenantHandler) Deletion(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	tenantID := chi.URLParam(r, "id")
	if tenantID == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("tenant ID is required"))
		return
	}
	ctx = actOnTenant(ctx, tenantID)
	if !h.isAdminKey(r.Header.Get("X-Admin-Key")) {
		member, err := h.isMember(ctx, uc, tenantID)
		if err != nil {
			h.logger.Error("failed to read the caller's memberships", "tenant", tenantID, "error", err)
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
			return
		}
		if !member {
			h.answerNonMember(ctx, w, uc, tenantID)
			return
		}
	}

	status, err := h.deletionStatus(ctx, tenantID)
	if err != nil {
		h.logger.Error("failed to read the tenant deletion", "tenant", tenantID, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if status == nil {
		httpio.WriteErrorJSON(w, http.StatusNotFound, "NO_DELETION", "This team has no deletion request")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(status)
}

// requesterUserID is the identity a deletion request records as its requester: the user's, and
// none for an operator's admin key.
func requesterUserID(isAdmin bool, uc *auth.UserContext) string {
	if isAdmin {
		return ""
	}
	return uc.UserID
}

// isMember reports whether the caller belongs to the tenant.
func (h *TenantHandler) isMember(ctx context.Context, uc *auth.UserContext, tenantID string) (bool, error) {
	if h.members == nil {
		return uc.TenantID == tenantID, nil
	}
	memberships, err := h.members.GetMemberships(ctx, uc.UserID)
	if err != nil {
		return false, err
	}
	for _, m := range memberships {
		if m.TenantID == tenantID {
			return true, nil
		}
	}
	return false, nil
}

// answerNonMember answers a caller who does not belong to the tenant: 410 TENANT_DELETED to the
// user who asked for the deletion of a tenant the purge removed, and to anyone else the refusal
// the auth middleware gives a team the caller is not a member of, which says nothing of whether
// the team exists.
func (h *TenantHandler) answerNonMember(ctx context.Context, w http.ResponseWriter, uc *auth.UserContext, tenantID string) {
	tomb, err := h.deletionStore.GetTombstone(ctx, tenantID)
	if err != nil {
		h.logger.Error("failed to read the tenant tombstone", "tenant", tenantID, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if tomb == nil || tomb.RequestedByUserID == "" || tomb.RequestedByUserID != uc.UserID {
		// The body of the auth middleware's refusal, field for field.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"code": "TENANT_NOT_FOUND", "message": "You are not a member of the requested team",
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":         TenantDeletedCode,
		"message":      "This team was deleted; its deletion is complete.",
		"id":           tenantID,
		"status":       DeletionStatusDeleted,
		"completed_at": tomb.DeletedAt,
	})
}

func (h *TenantHandler) deletionStatus(ctx context.Context, tenantID string) (*TenantDeletionStatus, error) {
	record, err := h.deletionStore.GetPendingDeletion(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if record != nil {
		projects, err := h.deletionStore.CountProjects(ctx, tenantID)
		if err != nil {
			return nil, err
		}
		requested := record.RequestedAt
		status := &TenantDeletionStatus{
			TenantID: tenantID, Status: DeletionStatusPending, RequestedAt: &requested,
			GraceUntil: record.GraceUntil, StartedAt: record.StartedAt, ProjectsRemaining: projects,
		}
		if record.State == ports.TenantDeletionDeleting {
			status.Status = DeletionStatusDeleting
		}
		if b := record.Blocker; b != nil {
			switch b.Kind {
			case ports.TenantDeletionWaiting:
				status.WaitingFor = b
			case ports.TenantDeletionFailed:
				status.LastError = b
			}
		}
		return status, nil
	}
	tomb, err := h.deletionStore.GetTombstone(ctx, tenantID)
	if err != nil || tomb == nil {
		return nil, err
	}
	completed := tomb.DeletedAt
	return &TenantDeletionStatus{TenantID: tenantID, Status: DeletionStatusDeleted, CompletedAt: &completed}, nil
}

// TenantBeingDeletedCode is the code of the refusal of a change to a tenant whose deletion
// runs. Its field names are a stability contract with the CLI and the dashboard.
const TenantBeingDeletedCode = "TENANT_BEING_DELETED"

// RequireNotBeingDeleted refuses, with 409 TENANT_BEING_DELETED, a request that would create
// or change what runs in a tenant whose deletion a worker took (#874): a project created or a
// deploy accepted then would outlive the purge, or keep the worker waiting for it. A tenant
// still in its grace period works as before. A store that cannot answer refuses the request:
// the gate fails closed. A nil store passes every request.
func RequireNotBeingDeleted(store TenantDeletionStore, tenantFrom func(r *http.Request) string, logger *slog.Logger) func(http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantID := tenantFrom(r)
			if store == nil || tenantID == "" {
				next.ServeHTTP(w, r)
				return
			}
			record, err := store.GetPendingDeletion(actOnTenant(r.Context(), tenantID), tenantID)
			if err != nil {
				logger.Error("tenant deletion state unreadable; refusing the request", "tenant", tenantID, "error", err)
				httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrPlatformDegraded.Wrap(
					"the team's deletion state could not be read; retry or contact support"))
				return
			}
			if record == nil || record.State != ports.TenantDeletionDeleting {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": TenantBeingDeletedCode,
				"message": "This team is being deleted and can no longer be restored, so nothing can be created or deployed in it. " +
					"GET /api/v1/tenants/" + tenantID + "/deletion shows the progress.",
				"tenant_id": tenantID,
			})
		})
	}
}
