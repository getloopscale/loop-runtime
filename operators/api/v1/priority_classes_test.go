// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import "testing"

// The api renders a tenant's app pods with the class of its plan, and every cell holds the
// classes this table lists (getloopscale/loop-runtime#682). Both read this one table.
func TestPlanTierPriorityClass(t *testing.T) {
	cases := map[PlanTier]TenantPriorityClass{
		PlanStarter:    {Name: "loop-runtime-tenant-starter", Value: 100, Preemption: "Never"},
		PlanPro:        {Name: "loop-runtime-tenant-growth", Value: 500, Preemption: "PreemptLowerPriority"},
		PlanTeam:       {Name: "loop-runtime-tenant-growth", Value: 500, Preemption: "PreemptLowerPriority"},
		PlanGrowth:     {Name: "loop-runtime-tenant-growth", Value: 500, Preemption: "PreemptLowerPriority"},
		PlanEnterprise: {Name: "loop-runtime-tenant-enterprise", Value: 1000, Preemption: "PreemptLowerPriority"},
		// A value the table does not know never gets more than starter.
		PlanTier("platinum"): {Name: "loop-runtime-tenant-starter", Value: 100, Preemption: "Never"},
		PlanTier(""):         {Name: "loop-runtime-tenant-starter", Value: 100, Preemption: "Never"},
	}
	for plan, want := range cases {
		if got := plan.PriorityClass(); got != want {
			t.Errorf("PlanTier(%q).PriorityClass() = %+v, want %+v", plan, got, want)
		}
	}
}

func TestTenantPriorityClassesHoldsTheClassOfEveryPlanOnce(t *testing.T) {
	listed := map[string]TenantPriorityClass{}
	for _, class := range TenantPriorityClasses() {
		if _, twice := listed[class.Name]; twice {
			t.Errorf("class %s is listed twice", class.Name)
		}
		listed[class.Name] = class
	}
	for _, plan := range []PlanTier{PlanStarter, PlanPro, PlanTeam, PlanGrowth, PlanEnterprise} {
		want := plan.PriorityClass()
		if got, ok := listed[want.Name]; !ok || got != want {
			t.Errorf("the class of plan %s, %+v, is not listed as is: %+v", plan, want, got)
		}
	}
	if len(listed) != 3 {
		t.Errorf("%d classes listed, want the 3 tiers", len(listed))
	}
}
