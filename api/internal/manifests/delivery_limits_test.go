// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func TestDeliveryLimitsComeFromThePlanCaps(t *testing.T) {
	got, err := DeliveryLimits(PlanCaps{MaxReplicasPerService: 5, VCPUMillicores: 2000, RAMMB: 2048}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxReplicas != 5 {
		t.Errorf("MaxReplicas = %d, want 5", got.MaxReplicas)
	}
	for name, c := range map[string]struct{ got, want resource.Quantity }{
		"cpu":               {got.ContainerCPU, resource.MustParse("2")},
		"memory":            {got.ContainerMemory, resource.MustParse("2Gi")},
		"ephemeral storage": {got.ContainerEphemeralStorage, resource.MustParse(AppEphemeralStorageLimit)},
	} {
		if c.got.Cmp(c.want) != 0 {
			t.Errorf("container %s = %s, want %s", name, c.got.String(), c.want.String())
		}
	}
}

func TestDeliveryLimitsRefuseAPlanWithoutAFiniteCap(t *testing.T) {
	for name, caps := range map[string]PlanCaps{
		"replicas": {MaxReplicasPerService: -1, VCPUMillicores: 2000, RAMMB: 2048},
		"cpu":      {MaxReplicasPerService: 5, VCPUMillicores: 0, RAMMB: 2048},
		"memory":   {MaxReplicasPerService: 5, VCPUMillicores: 2000, RAMMB: -1},
	} {
		if _, err := DeliveryLimits(caps, false); !errors.Is(err, ErrNoFiniteLimit) {
			t.Errorf("%s: err = %v, want ErrNoFiniteLimit", name, err)
		}
	}
}

// The renderer's app container must fit in the bounds, or the cell refuses every pod.
func TestDeliveryLimitsHoldTheContainerTheRendererWrites(t *testing.T) {
	starter := PlanCaps{MaxReplicasPerService: 2, VCPUMillicores: 500, RAMMB: 512}
	if _, err := DeliveryLimits(starter, false); err != nil {
		t.Errorf("the starter caps against the rendered container: %v", err)
	}
	below := PlanCaps{MaxReplicasPerService: 2, VCPUMillicores: 400, RAMMB: 512}
	if _, err := DeliveryLimits(below, false); !errors.Is(err, ErrRenderedAboveThePlan) {
		t.Errorf("cpu cap below the rendered limit: err = %v, want ErrRenderedAboveThePlan", err)
	}
	if _, err := DeliveryLimits(below, true); err != nil {
		t.Errorf("the lean container fits a 400m cap: %v", err)
	}
	smallMemory := PlanCaps{MaxReplicasPerService: 2, VCPUMillicores: 500, RAMMB: 256}
	if _, err := DeliveryLimits(smallMemory, false); !errors.Is(err, ErrRenderedAboveThePlan) {
		t.Errorf("memory cap below the rendered limit: err = %v, want ErrRenderedAboveThePlan", err)
	}
}
