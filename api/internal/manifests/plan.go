// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import "context"

// PlanSource answers a tenant's subscription plan.
type PlanSource interface {
	GetTenantPlan(ctx context.Context, tenantID string) (string, error)
}

// ResolvePlan returns the plan a caller renders a tenant's manifests with.
func ResolvePlan(ctx context.Context, plans PlanSource, tenantID string) (string, error) {
	return "", nil
}
