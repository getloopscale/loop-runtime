// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package planlimits answers the platform services that enforce a limit of the tenant's plan
// themselves (loopdatabases caps a customer database's size). The API is the one source of
// the plan and its limits; a service asks here instead of reading the API's tables.
package planlimits

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/pkg/domain"
)

// Route is where a service reads a tenant's plan and limits.
const Route = "/internal/v1/tenants/{tenantID}/plan-limits"

// Limit is one row of plan_limits: nil is no limit.
type Limit struct {
	Hard *int64 `json:"hard_limit"`
	Soft *int64 `json:"soft_limit"`
}

// Answer is the plan of a tenant and every limit of that plan, by metric.
type Answer struct {
	TenantID string           `json:"tenant_id"`
	Plan     string           `json:"plan"`
	Limits   map[string]Limit `json:"limits"`
}

// Store reads tenants, their plan and the plan's limits.
type Store interface {
	TenantExists(ctx context.Context, tenantID string) (bool, error)
	// GetTenantPlan answers "" for a tenant with no subscription.
	GetTenantPlan(ctx context.Context, tenantID string) (string, error)
	ListLimits(ctx context.Context, plan string) (map[string]Limit, error)
	// ListAccountLimitOverrides answers the active overrides of the tenant's account, by
	// metric (account_limit_overrides, migration 000096).
	ListAccountLimitOverrides(ctx context.Context, tenantID string) (map[string]int64, error)
}

// Handler serves Route.
type Handler struct {
	store  Store
	logger *slog.Logger
}

// NewHandler builds the handler over a cross-tenant store.
func NewHandler(store Store, logger *slog.Logger) *Handler {
	return &Handler{store: store, logger: logger}
}

// ServeHTTP answers the tenant's plan and every limit of it, raised by the overrides of the
// tenant's account as PlanLimiter raises them. A tenant with no subscription is on the starter
// plan, as every other gate reads it.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenantID := chi.URLParam(r, "tenantID")
	exists, err := h.store.TenantExists(ctx, tenantID)
	if err != nil {
		h.fail(w, tenantID, "read the tenant", err)
		return
	}
	if !exists {
		httpio.WriteErrorJSON(w, http.StatusNotFound, "tenant_not_found", "no tenant "+tenantID)
		return
	}
	plan, err := h.store.GetTenantPlan(ctx, tenantID)
	if err != nil {
		h.fail(w, tenantID, "read the plan", err)
		return
	}
	if plan == "" {
		plan = string(domain.PlanTierStarter)
	}
	limits, err := h.store.ListLimits(ctx, plan)
	if err != nil {
		h.fail(w, tenantID, "read the limits of plan "+plan, err)
		return
	}
	if len(limits) == 0 {
		// A plan with no rows is a broken seed. Answering it as "no limits" would lift every
		// cap of the services that ask.
		h.logger.Error("plan limits: the plan has no limits", "tenant_id", tenantID, "plan", plan)
		httpio.WriteErrorJSON(w, http.StatusInternalServerError, "plan_without_limits", "plan "+plan+" has no limits")
		return
	}
	overrides, err := h.store.ListAccountLimitOverrides(ctx, tenantID)
	if err != nil {
		h.fail(w, tenantID, "read the limit overrides", err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, Answer{TenantID: tenantID, Plan: plan, Limits: applyOverrides(limits, overrides)})
}

// applyOverrides raises each hard limit to the account's override where the override is the
// larger, the rule of enforcement.EffectiveHardLimit: an unlimited (nil) limit stays
// unlimited, and an override of a metric the plan has no row for is the limit.
func applyOverrides(limits map[string]Limit, overrides map[string]int64) map[string]Limit {
	effective := make(map[string]Limit, len(limits)+len(overrides))
	for metric, limit := range limits {
		effective[metric] = limit
	}
	for metric, override := range overrides {
		limit, planned := effective[metric]
		if planned && limit.Hard == nil {
			continue
		}
		if !planned || override > *limit.Hard {
			raised := override
			limit.Hard = &raised
			effective[metric] = limit
		}
	}
	return effective
}

func (h *Handler) fail(w http.ResponseWriter, tenantID, what string, err error) {
	h.logger.Error("plan limits: "+what+" failed", "tenant_id", tenantID, "error", err)
	httpio.WriteErrorJSON(w, http.StatusInternalServerError, "internal_error", "could not "+what)
}
