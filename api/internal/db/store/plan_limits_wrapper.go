// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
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
//
// The plan is the one the Account's standing grants (api/internal/billing/standing): a
// subscription in Stripe's retries keeps its plan, a canceled one is Starter.
type PlanLimitsStore struct {
	DB db.DBTX
	// Standing is the grace period policy the plan and the standing are evaluated with.
	Standing standing.Policy
	// Now is the clock the grace period is measured on; nil is time.Now.
	Now func() time.Time
}

// NewPlanLimitsStore builds the adapter over a cross-tenant connection.
func NewPlanLimitsStore(crossTenant db.DBTX, policy standing.Policy) *PlanLimitsStore {
	return &PlanLimitsStore{DB: crossTenant, Standing: policy}
}

var (
	_ enforcement.LimitsStore           = (*PlanLimitsStore)(nil)
	_ enforcement.AccountLimitOverrides = (*PlanLimitsStore)(nil)
	_ planlimits.Store                  = (*PlanLimitsStore)(nil)
	_ standing.Source                   = (*PlanLimitsStore)(nil)
)

// activeOverrides is the filter of the unexpired overrides of the Account of
// tenant $1 (account_limit_overrides, migration 000096).
const activeOverrides = ` FROM account_limit_overrides
	WHERE account_id = (SELECT account_id FROM tenants WHERE id = $1)
	  AND (expires_at IS NULL OR expires_at > now())`

// GetAccountLimitOverride answers the active override of metric for the
// tenant's Account, and false when it has none or the one it has expired.
func (s *PlanLimitsStore) GetAccountLimitOverride(ctx context.Context, tenantID, metric string) (int, bool, error) {
	if s == nil || s.DB == nil {
		return 0, false, fmt.Errorf("plan limits store: no database configured")
	}
	var limit int
	err := s.DB.QueryRow(ctx, "SELECT hard_limit"+activeOverrides+" AND metric = $2", tenantID, metric).Scan(&limit)
	if errors.Is(err, db.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("plan limits store: %s override for tenant %s: %w", metric, tenantID, err)
	}
	return limit, true, nil
}

// ListAccountLimitOverrides answers every active override of the tenant's
// Account, by metric.
func (s *PlanLimitsStore) ListAccountLimitOverrides(ctx context.Context, tenantID string) (map[string]int64, error) {
	if s == nil || s.DB == nil {
		return nil, fmt.Errorf("plan limits store: no database configured")
	}
	rows, err := s.DB.Query(ctx, "SELECT metric, hard_limit"+activeOverrides, tenantID)
	if err != nil {
		return nil, fmt.Errorf("plan limits store: overrides for tenant %s: %w", tenantID, err)
	}
	defer rows.Close()
	overrides := map[string]int64{}
	for rows.Next() {
		var metric string
		var limit int64
		if err := rows.Scan(&metric, &limit); err != nil {
			return nil, fmt.Errorf("plan limits store: overrides for tenant %s: %w", tenantID, err)
		}
		overrides[metric] = limit
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plan limits store: overrides for tenant %s: %w", tenantID, err)
	}
	return overrides, nil
}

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
// subscription per Account since M2, UNIQUE(account_id)), joining through
// tenants.account_id (NOT NULL since M3 000044). It is the plan the Account's standing
// grants. An Account with no subscription answers ("", nil): the Starter cap, never an
// outage.
func (s *PlanLimitsStore) GetAccountPlanByTenant(ctx context.Context, tenantID string) (string, error) {
	st, found, err := s.accountStanding(ctx, tenantID)
	if err != nil || !found {
		return "", err
	}
	return st.Plan, nil
}

// AccountStanding answers the standing of the tenant's Account.
func (s *PlanLimitsStore) AccountStanding(ctx context.Context, tenantID string) (standing.Standing, error) {
	st, _, err := s.accountStanding(ctx, tenantID)
	return st, err
}

func (s *PlanLimitsStore) accountStanding(ctx context.Context, tenantID string) (standing.Standing, bool, error) {
	if s == nil || s.DB == nil {
		return standing.Standing{}, false, fmt.Errorf("plan limits store: no database configured")
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	st, found, err := readAccountStanding(s.DB.QueryRow(ctx, accountSubscriptionQuery, tenantID), s.Standing, now(), tenantID)
	if err != nil {
		return standing.Standing{}, false, fmt.Errorf("plan limits store: %w", err)
	}
	return st, found, nil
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

// TenantExists says whether a tenant row exists. Like the plan lookups it needs the
// cross-tenant connection: `tenants` is under Row Level Security.
func (s *PlanLimitsStore) TenantExists(ctx context.Context, tenantID string) (bool, error) {
	if s == nil || s.DB == nil {
		return false, fmt.Errorf("plan limits store: no database configured")
	}
	var exists bool
	if err := s.DB.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM tenants WHERE id = $1)", tenantID).Scan(&exists); err != nil {
		return false, fmt.Errorf("plan limits store: tenant %s: %w", tenantID, err)
	}
	return exists, nil
}

// ListLimits returns every limit of a plan, by metric, with NULL as nil (no limit). A plan
// with no rows is an empty map.
func (s *PlanLimitsStore) ListLimits(ctx context.Context, plan string) (map[string]planlimits.Limit, error) {
	if s == nil || s.DB == nil {
		return nil, fmt.Errorf("plan limits store: no database configured")
	}
	rows, err := s.DB.Query(ctx, "SELECT metric, hard_limit, soft_limit FROM plan_limits WHERE plan = $1", plan)
	if err != nil {
		return nil, fmt.Errorf("plan limits store: limits of plan %s: %w", plan, err)
	}
	defer rows.Close()
	limits := map[string]planlimits.Limit{}
	for rows.Next() {
		var metric string
		var limit planlimits.Limit
		if err := rows.Scan(&metric, &limit.Hard, &limit.Soft); err != nil {
			return nil, fmt.Errorf("plan limits store: limits of plan %s: %w", plan, err)
		}
		limits[metric] = limit
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("plan limits store: limits of plan %s: %w", plan, err)
	}
	return limits, nil
}
