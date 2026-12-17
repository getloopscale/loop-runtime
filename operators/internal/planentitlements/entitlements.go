// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package planentitlements is the one place that says what a subscription
// plan buys on the runtime cluster: scheduling priority, registry quota and
// the extra RBAC an environment's deployer gets. The tenant and environment
// controllers read it instead of each switching on the plan.
package planentitlements

import (
	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// Entitlements is what one plan tier grants.
type Entitlements struct {
	// Priority is the PriorityClass the tenant's app pods run at. The table lives in
	// operators/api (PlanTier.PriorityClass), which the api's renderer reads too.
	Priority loopruntimev1.TenantPriorityClass
	// ManagesSecrets lets the environment deployer manage Secrets.
	ManagesSecrets bool
	// ManagesNetworking lets the environment deployer manage Ingresses and
	// NetworkPolicies.
	ManagesNetworking bool
}

var (
	starter = Entitlements{
		Priority: loopruntimev1.PlanStarter.PriorityClass(),
	}
	// paid is the mid tier.
	paid = Entitlements{
		Priority:       loopruntimev1.PlanPro.PriorityClass(),
		ManagesSecrets: true,
	}
	enterprise = Entitlements{
		Priority:          loopruntimev1.PlanEnterprise.PriorityClass(),
		ManagesSecrets:    true,
		ManagesNetworking: true,
	}
)

// For returns the entitlements of plan. Pro and team share the paid tier,
// as does the legacy "growth" name for pro; any value this table does not
// know gets starter, so an unexpected plan never grants more.
func For(plan loopruntimev1.PlanTier) Entitlements {
	switch plan {
	case loopruntimev1.PlanPro, loopruntimev1.PlanTeam, loopruntimev1.PlanGrowth:
		return paid
	case loopruntimev1.PlanEnterprise:
		return enterprise
	default:
		return starter
	}
}
