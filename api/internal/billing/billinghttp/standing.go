// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package billinghttp

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// WithStanding wires the standing GET /api/v1/billing/standing answers.
func (h *BillingHandler) WithStanding(source standing.Source) *BillingHandler {
	h.standing = source
	return h
}

// StandingResponse is the JSON shape of GET /api/v1/billing/standing. Field names are a
// stability contract with the dashboard and the CLI: add fields, never rename.
//
// State is good, grace, suspended or lapsed (api/internal/billing/standing). Plan is the
// plan the Account is entitled to, the one every limit is read from. GraceEndsAt is when
// a delinquent Account is (or was) suspended, and null for any other.
type StandingResponse struct {
	State       string     `json:"state"`
	Plan        string     `json:"plan"`
	GraceEndsAt *time.Time `json:"grace_ends_at"`
}

// Standing handles GET /api/v1/billing/standing: what the Account's subscription allows its
// workloads to do, so the dashboard can tell the owner before a suspension and why after it.
func (h *BillingHandler) Standing(w http.ResponseWriter, r *http.Request) {
	uc := auth.GetUserContext(r.Context())
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	if uc.TenantID == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden)
		return
	}
	if h.standing == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrPlatformDegraded.Wrap("the billing standing is not available on this API"))
		return
	}
	st, err := h.standing.AccountStanding(r.Context(), uc.TenantID)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "billing standing unreadable", "tenant_id", uc.TenantID, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrPlatformDegraded.Wrap("the billing standing could not be read; retry or contact support"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(standingResponse(st)); err != nil {
		h.logger.ErrorContext(r.Context(), "write billing standing", "tenant_id", uc.TenantID, "error", err)
	}
}

// standingResponse is the body of GET /api/v1/billing/standing. Its deadline is written as
// encoding/json writes a time.Time (RFC 3339 with the fraction), as the 402 writes it.
func standingResponse(st standing.Standing) StandingResponse {
	resp := StandingResponse{State: string(st.State), Plan: st.Plan}
	if !st.GraceEndsAt.IsZero() {
		end := st.GraceEndsAt.UTC()
		resp.GraceEndsAt = &end
	}
	return resp
}
