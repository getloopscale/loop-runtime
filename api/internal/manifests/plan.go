// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"context"
	"errors"
	"fmt"
)

// PlanSource answers a tenant's subscription plan: the plan of its Account's active
// subscription, or "" when there is none. store.PlanLimitsStore implements it, over the
// cross-tenant pool.
type PlanSource interface {
	GetTenantPlan(ctx context.Context, tenantID string) (string, error)
}

// starterPlan is what a tenant with no active subscription is on.
const starterPlan = "starter"

// ResolvePlan returns the plan every render of a tenant's manifests uses
// (getloopscale/loop-runtime#682). The plan sets the PriorityClass in the pod template, so
// the deploy, the domain provisioner, the scaler, a promotion and a rollback must agree on
// it: one rendering a paid tenant as starter would move its app to another class, and the
// next render would move it back, restarting it each time.
//
// No subscription is starter. A failed lookup is an error, never starter: the caller
// retries or fails the operation instead of rendering the app at the wrong priority.
func ResolvePlan(ctx context.Context, plans PlanSource, tenantID string) (string, error) {
	if plans == nil {
		return "", errors.New("manifests: no plan source to resolve the tenant's plan")
	}
	plan, err := plans.GetTenantPlan(ctx, tenantID)
	if err != nil {
		return "", fmt.Errorf("manifests: plan of tenant %s: %w", tenantID, err)
	}
	if plan == "" {
		return starterPlan, nil
	}
	return plan, nil
}

// AppRequestBodyMetric is the plan_limits metric of the largest request body an app route
// takes, in MiB (migration 000082, #678).
const AppRequestBodyMetric = "app_request_body_mb"

// NoRequestBodyLimit is the AppRequestBodyLimit of a plan whose app_request_body_mb has no
// hard limit: its app routes get no body cap.
const NoRequestBodyLimit int64 = -1

// TenantPlanSource answers a tenant's plan and the limits of a plan. store.PlanLimitsStore
// implements it.
type TenantPlanSource interface {
	PlanSource
	GetLimits(ctx context.Context, plan, metric string) (hard, soft int, err error)
}

// TenantPlan is what every render of a tenant's manifests reads from its plan.
type TenantPlan struct {
	Name                string
	AppRequestBodyLimit int64
}

// ResolveTenantPlan returns the tenant's plan and the plan's limits its manifests carry, for
// every render of a release: the deploy, the domain provisioner, the scaler, a promotion and
// a rollback read the same source, so they render the same routes.
//
// The body cap is the plan's app_request_body_mb in MiB. A NULL hard limit is no cap. A plan
// without the row, or a failed read, is an error and never a default: a guess would change
// the tenant's routes at the next render with the real value.
func ResolveTenantPlan(ctx context.Context, plans TenantPlanSource, tenantID string) (TenantPlan, error) {
	if plans == nil {
		return TenantPlan{}, errors.New("manifests: no plan source to resolve the tenant's plan")
	}
	plan, err := ResolvePlan(ctx, plans, tenantID)
	if err != nil {
		return TenantPlan{}, err
	}
	hard, _, err := plans.GetLimits(ctx, plan, AppRequestBodyMetric)
	if err != nil {
		return TenantPlan{}, fmt.Errorf("manifests: %s of plan %s: %w", AppRequestBodyMetric, plan, err)
	}
	switch {
	case hard < 0:
		return TenantPlan{Name: plan, AppRequestBodyLimit: NoRequestBodyLimit}, nil
	case hard == 0:
		return TenantPlan{}, fmt.Errorf("manifests: plan %s has no %s limit in plan_limits", plan, AppRequestBodyMetric)
	}
	return TenantPlan{Name: plan, AppRequestBodyLimit: int64(hard) << 20}, nil
}
