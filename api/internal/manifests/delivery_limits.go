// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"

	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// PlanCaps are a plan's hard caps the cell bounds an environment by, from plan_limits:
// max_replicas_per_service, vcpu_millicores and ram_mb. A cap of zero or less is a plan
// without a finite value for it.
type PlanCaps struct {
	MaxReplicasPerService int
	VCPUMillicores        int
	RAMMB                 int
}

// ErrNoFiniteLimit is a plan without a finite cap for a metric the cell bounds every
// environment by.
var ErrNoFiniteLimit = errors.New("the plan has no finite limit")

// ErrRenderedAboveThePlan is a container limit the renderer writes above the plan's cap: the
// cell would refuse every pod of the environment.
var ErrRenderedAboveThePlan = errors.New("the renderer writes a container limit above the plan's cap")

// DeliveryLimits are the limits a cell that delivers by operator holds an environment's
// workloads to: the plan's replicas per service and its CPU and memory as each container's
// bound, and the ephemeral storage limit every app container is rendered with. The CPU and
// memory limits this renderer writes on an app container, with lean resources or without,
// must fit inside them, or the cell would refuse the release.
func DeliveryLimits(caps PlanCaps, leanResources bool) (apiv1.EnvironmentLimits, error) {
	for _, c := range []struct {
		metric string
		value  int
	}{
		{"max_replicas_per_service", caps.MaxReplicasPerService},
		{"vcpu_millicores", caps.VCPUMillicores},
		{"ram_mb", caps.RAMMB},
	} {
		if c.value <= 0 {
			return apiv1.EnvironmentLimits{}, fmt.Errorf("%w: %s", ErrNoFiniteLimit, c.metric)
		}
	}
	limits := apiv1.EnvironmentLimits{
		MaxReplicas:               int32(min(caps.MaxReplicasPerService, 1<<31-1)), //nolint:gosec // bounded above
		ContainerCPU:              *resource.NewMilliQuantity(int64(caps.VCPUMillicores), resource.DecimalSI),
		ContainerMemory:           *resource.NewQuantity(int64(caps.RAMMB)<<20, resource.BinarySI),
		ContainerEphemeralStorage: resource.MustParse(AppEphemeralStorageLimit),
	}
	rendered := RenderInput{LeanResources: leanResources}
	for _, c := range []struct {
		name     string
		rendered string
		bound    resource.Quantity
	}{
		{"cpu", rendered.cpuLimit(), limits.ContainerCPU},
		{"memory", rendered.memoryLimit(), limits.ContainerMemory},
	} {
		written := resource.MustParse(c.rendered)
		if written.Cmp(c.bound) > 0 {
			return apiv1.EnvironmentLimits{}, fmt.Errorf("%w: %s %s over %s", ErrRenderedAboveThePlan, c.name, c.rendered, c.bound.String())
		}
	}
	return limits, nil
}
