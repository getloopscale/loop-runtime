// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

// TenantPriorityClass is the scheduling priority a plan tier gives a tenant's app pods
// (getloopscale/loop-runtime#682). Under node pressure the scheduler places and keeps a
// higher class first, so a paid app is not evicted for a free one.
//
// This table is the one place that says it. The api renders every app pod with the class
// of its tenant's plan (manifests.RenderInput.Plan), the cell helmfile installs every class
// listed here on every cell (infra/helm/tenant-priority-classes, checked against this table
// by infra/tests/charts), and the tenant operator checks that the tenant's cell holds its
// class. Value and preemption are immutable on a PriorityClass: changing one means a new name.
// +kubebuilder:object:generate=false
type TenantPriorityClass struct {
	Name  string
	Value int32
	// Preemption is the class's preemptionPolicy: Never or PreemptLowerPriority.
	Preemption string
}

var (
	starterPriority = TenantPriorityClass{Name: "loop-runtime-tenant-starter", Value: 100, Preemption: "Never"}
	// The paid mid tier keeps the "growth" name that clusters carry from before pro and team.
	paidPriority       = TenantPriorityClass{Name: "loop-runtime-tenant-growth", Value: 500, Preemption: "PreemptLowerPriority"}
	enterprisePriority = TenantPriorityClass{Name: "loop-runtime-tenant-enterprise", Value: 1000, Preemption: "PreemptLowerPriority"}
)

// PriorityClass returns the class of plan p. Pro, team and the legacy growth share the paid
// tier; any value this table does not know gets starter, so an unexpected plan never runs
// above what it pays for.
func (p PlanTier) PriorityClass() TenantPriorityClass {
	switch p {
	case PlanPro, PlanTeam, PlanGrowth:
		return paidPriority
	case PlanEnterprise:
		return enterprisePriority
	default:
		return starterPriority
	}
}

// TenantPriorityClasses lists every tenant class, the set each cell holds.
func TenantPriorityClasses() []TenantPriorityClass {
	return []TenantPriorityClass{starterPriority, paidPriority, enterprisePriority}
}
