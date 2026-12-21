// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import "testing"

// An app that declares nothing runs 2 replicas of 100m and 128Mi: the entry
// footprint a new tenant reserves.
func TestDefaultAppDemandIsTwoDefaultReplicas(t *testing.T) {
	got, err := DefaultAppDemand(false)
	if err != nil {
		t.Fatalf("DefaultAppDemand: %v", err)
	}
	want := ResourceDemand{CPUMillis: 200, MemoryBytes: 2 * 128 << 20}
	if got != want {
		t.Fatalf("DefaultAppDemand = %+v, want %+v", got, want)
	}
}

// The preprod capacity run's tenant: five default apps request 1000m, and the
// replicas an app declares multiply its pod's requests.
func TestAppsDemandSumsReplicasTimesRequests(t *testing.T) {
	apps := []AppManifestInput{
		{Name: "a", Type: ServiceTypeServer, Port: 8080, ImageRef: "r/a:1"},
		{Name: "b", Type: ServiceTypeServer, Port: 8080, ImageRef: "r/b:1"},
		{Name: "c", Type: ServiceTypeServer, Port: 8080, ImageRef: "r/c:1"},
		{Name: "d", Type: ServiceTypeServer, Port: 8080, ImageRef: "r/d:1"},
		{Name: "e", Type: ServiceTypeWorker, ImageRef: "r/e:1", Replicas: 3},
	}

	got, err := AppsDemand(apps, false)

	if err != nil {
		t.Fatalf("AppsDemand: %v", err)
	}
	want := ResourceDemand{CPUMillis: (4*2 + 3) * 100, MemoryBytes: (4*2 + 3) * 128 << 20}
	if got != want {
		t.Fatalf("AppsDemand = %+v, want %+v", got, want)
	}
}

// Lean resources halve the default requests, and the demand follows them.
func TestAppsDemandFollowsLeanResources(t *testing.T) {
	got, err := DefaultAppDemand(true)
	if err != nil {
		t.Fatalf("DefaultAppDemand: %v", err)
	}
	if want := (ResourceDemand{CPUMillis: 100, MemoryBytes: 2 * 64 << 20}); got != want {
		t.Fatalf("DefaultAppDemand(lean) = %+v, want %+v", got, want)
	}
}

// An autoscaled workload declares no replicas; its demand is the floor its
// autoscaler holds it at, and a scale-to-zero app still reserves the one pod
// it starts with.
func TestAppsDemandCountsTheAutoscalerFloor(t *testing.T) {
	apps := []AppManifestInput{
		{Name: "hpa", Type: ServiceTypeServer, Port: 8080, ImageRef: "r/a:1", Autoscaling: &AutoscalingConfig{MinReplicas: 3, MaxReplicas: 6}},
		{Name: "zero", Type: ServiceTypeServer, Port: 8080, ImageRef: "r/b:1", Autoscaling: &AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3}},
		{Name: "worker", Type: ServiceTypeWorker, ImageRef: "r/c:1", Autoscaling: &AutoscalingConfig{MinReplicas: 2, MaxReplicas: 4}},
	}

	got, err := AppsDemand(apps, false)

	if err != nil {
		t.Fatalf("AppsDemand: %v", err)
	}
	want := ResourceDemand{CPUMillis: (3 + 1 + 2) * 100, MemoryBytes: (3 + 1 + 2) * 128 << 20}
	if got != want {
		t.Fatalf("AppsDemand = %+v, want %+v", got, want)
	}
}
