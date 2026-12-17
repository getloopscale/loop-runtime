// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

// TenantPriorityClass is the scheduling priority a plan tier gives a tenant's app pods.
// +kubebuilder:object:generate=false
type TenantPriorityClass struct {
	Name       string
	Value      int32
	Preemption string
}

// PriorityClass returns the class of plan p.
func (p PlanTier) PriorityClass() TenantPriorityClass { return TenantPriorityClass{} }

// TenantPriorityClasses lists every tenant class.
func TenantPriorityClasses() []TenantPriorityClass { return nil }
