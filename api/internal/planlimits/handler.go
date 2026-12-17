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

// ServeHTTP is not implemented yet.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotImplemented)
}
