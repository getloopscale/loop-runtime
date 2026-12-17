// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/planlimits"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
)

// PlanLimitsStore is the SQL adapter of enforcement.LimitsStore: it reads a
// tenant's plan from `subscriptions` and the (hard, soft) caps from
// `plan_limits`. It also answers GetAccountPlanByTenant, the optional
// capability PlanLimiter uses for the per-Account project cap.
//
// It MUST be given a cross-tenant connection — the background pool, running as
// loop_runtime_worker. `subscriptions` and `tenants` are under fail-closed Row Level
// Security (migration 000062), and the plan lookups carry no tenant scope: over
// the request pool (loop_runtime_api) every lookup sees no row, so every tenant reads
// as Starter. Scoping the session to the tenant would not be enough either: an
// Account has ONE subscription (UNIQUE(account_id)), held by one of its
// tenants, so the Account plan of any sibling tenant is another tenant's row.
// Measured against the migrated schema: a "pro" Account read "" through
// loop_runtime_api and "pro" through loop_runtime_worker, for both lookups.
type PlanLimitsStore struct {
	DB db.DBTX
}

// NewPlanLimitsStore builds the adapter over a cross-tenant connection.
func NewPlanLimitsStore(crossTenant db.DBTX) *PlanLimitsStore {
	return &PlanLimitsStore{DB: crossTenant}
}

var (
	_ enforcement.LimitsStore = (*PlanLimitsStore)(nil)
	_ planlimits.Store        = (*PlanLimitsStore)(nil)
)

// GetTenantPlan returns the plan a tenant is on: the plan of its Account's
// active subscription, or ("", nil) when there is none: the onboarding
// state, which domain.ResolvePlanTier maps to Starter.
//
// The subscription belongs to the Account and names only one of its tenants,
// so reading it by tenant_id made every other tenant of a paid Account read
// as Starter in cost enforcement, the plan limits and the Tenant CR
// (getloopscale/loop-console#487). A tenant's plan is its Account's plan.
func (s *PlanLimitsStore) GetTenantPlan(ctx context.Context, tenantID string) (string, error) {
	return s.GetAccountPlanByTenant(ctx, tenantID)
}

// GetAccountPlanByTenant resolves the plan of the tenant's Account (M4; one
// subscription per Account since M2 — UNIQUE(account_id)), joining through
// tenants.account_id (NOT NULL since M3 000044). Like GetTenantPlan, an
// Account with no active subscription answers ("", nil): the Starter cap,
// never an outage.
func (s *PlanLimitsStore) GetAccountPlanByTenant(ctx context.Context, tenantID string) (string, error) {
	return s.plan(ctx, "account plan", tenantID,
		`SELECT plan FROM subscriptions
		 WHERE account_id = (SELECT account_id FROM tenants WHERE id = $1)
		   AND status IN ('active', 'trialing') LIMIT 1`)
}

func (s *PlanLimitsStore) plan(ctx context.Context, what, tenantID, query string) (string, error) {
	if s == nil || s.DB == nil {
		return "", fmt.Errorf("plan limits store: no database configured")
	}
	var plan string
	err := s.DB.QueryRow(ctx, query, tenantID).Scan(&plan)
	if errors.Is(err, db.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("plan limits store: %s for tenant %s: %w", what, tenantID, err)
	}
	return plan, nil
}

// GetLimits returns the (hard, soft) caps of a plan for a metric: a NULL
// hard_limit is -1 (unlimited), a NULL soft_limit is 0 (no soft cap), and a
// missing row is (0, 0, nil) — the sentinel PlanLimiter denies on.
func (s *PlanLimitsStore) GetLimits(ctx context.Context, plan, metric string) (int, int, error) {
	if s == nil || s.DB == nil {
		return 0, 0, fmt.Errorf("plan limits store: no database configured")
	}
	var hard, soft *int64
	err := s.DB.QueryRow(ctx,
		"SELECT hard_limit, soft_limit FROM plan_limits WHERE plan = $1 AND metric = $2",
		plan, metric,
	).Scan(&hard, &soft)
	if errors.Is(err, db.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("plan limits store: %s limit of plan %s: %w", metric, plan, err)
	}
	hardVal := -1
	if hard != nil {
		hardVal = int(*hard)
	}
	softVal := 0
	if soft != nil {
		softVal = int(*soft)
	}
	return hardVal, softVal, nil
}

// TenantExists says whether a tenant row exists.
func (s *PlanLimitsStore) TenantExists(ctx context.Context, tenantID string) (bool, error) {
	return false, fmt.Errorf("plan limits store: TenantExists not implemented")
}

// ListLimits returns every limit of a plan, by metric.
func (s *PlanLimitsStore) ListLimits(ctx context.Context, plan string) (map[string]planlimits.Limit, error) {
	return nil, fmt.Errorf("plan limits store: ListLimits not implemented")
}
