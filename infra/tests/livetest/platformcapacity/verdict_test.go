// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"strings"
	"testing"
	"time"
)

func healthyStep(apps int) StepResult {
	return StepResult{
		Apps: apps, Deploys: apps, DeploySucceeded: apps, DeploySuccessRate: 1,
		TimeToActive: Summary{Count: apps, P50: 3 * time.Minute, P95: 6 * time.Minute, P99: 7 * time.Minute},
		Edge:         LoadResult{Requests: 1000, Latency: Summary{Count: 1000, P50: 40 * time.Millisecond, P95: 120 * time.Millisecond, P99: 300 * time.Millisecond}},
		Clusters:     []ClusterSample{{Name: "cell-0", Nodes: 3, CPUAllocatable: 6, CPURequested: 3, MemoryAllocatable: 24e9, MemoryRequested: 8e9, PodsAllocatable: 330, PodsRunning: 90}},
	}
}

func TestEvaluateSLOs_AHealthyStepBreachesNothing(t *testing.T) {
	if breaches := EvaluateSLOs(healthyStep(10), DefaultSLOs()); len(breaches) != 0 {
		t.Errorf("breaches = %v", breaches)
	}
}

func TestEvaluateSLOs_NamesEveryBreachWithTheMeasureAndTheObjective(t *testing.T) {
	step := healthyStep(50)
	step.DeploySucceeded, step.DeploySuccessRate = 45, 0.9
	step.TimeToActive.P95 = 20 * time.Minute
	step.Edge.Latency.P95, step.Edge.Latency.P99 = 900*time.Millisecond, 3*time.Second
	step.Edge.Errors, step.Edge.ErrorRate = 50, 0.05

	breaches := strings.Join(EvaluateSLOs(step, DefaultSLOs()), "\n")

	for _, want := range []string{"deploy success rate 0.900 < 0.950", "time to ACTIVE p95 20m0s > 15m0s",
		"edge p95 900ms > 800ms", "edge p99 3s > 2s", "edge error rate 0.0500 > 0.0100"} {
		if !strings.Contains(breaches, want) {
			t.Errorf("missing %q in\n%s", want, breaches)
		}
	}
}

func TestEvaluateSLOs_AStepWithAppsAndNoMeasuredRequestBreaches(t *testing.T) {
	step := healthyStep(10)
	step.Edge = LoadResult{}
	if breaches := EvaluateSLOs(step, DefaultSLOs()); len(breaches) != 1 || !strings.Contains(breaches[0], "no request") {
		t.Errorf("breaches = %v", breaches)
	}
}

func TestGeneratorSaturated_WhenItCouldNotSendWhatWasAsked(t *testing.T) {
	if GeneratorSaturated(LoadResult{Requests: 990, Dropped: 10}) {
		t.Error("1% dropped is within what the generator may miss")
	}
	if !GeneratorSaturated(LoadResult{Requests: 900, Dropped: 100}) {
		t.Error("10% dropped: the measure is the generator's, not the platform's")
	}
}

func TestFindSaturation_PlanAndRateLimitsComeFirst(t *testing.T) {
	step := healthyStep(100)
	step.DeployFailures = map[string]int{FailurePlanLimit: 3}
	got := FindSaturation(step, nil, 0.85)
	if got == nil || got.Resource != "plan limit (HTTP 402)" {
		t.Errorf("saturation = %+v", got)
	}
}

func TestFindSaturation_PendingPodsBeforeRatios(t *testing.T) {
	step := healthyStep(100)
	step.Clusters = append(step.Clusters, ClusterSample{Name: "build", PodsPending: 4, CPUAllocatable: 8, CPURequested: 7.9})
	got := FindSaturation(step, nil, 0.85)
	if got == nil || got.Cluster != "build" || got.Resource != "schedulable capacity (pods Pending)" {
		t.Errorf("saturation = %+v", got)
	}
}

func TestFindSaturation_TheHighestRatioAboveTheThreshold(t *testing.T) {
	step := healthyStep(100)
	step.Clusters = []ClusterSample{
		{Name: "cell-0", CPUAllocatable: 10, CPURequested: 8.7, MemoryAllocatable: 10, MemoryRequested: 5, PodsAllocatable: 100, PodsRunning: 50},
		{Name: "cell-1", CPUAllocatable: 10, CPURequested: 5, MemoryAllocatable: 10, MemoryRequested: 5, PodsAllocatable: 100, PodsRunning: 96},
	}
	got := FindSaturation(step, nil, 0.85)
	if got == nil || got.Cluster != "cell-1" || got.Resource != "pod slots" || got.Ratio != 0.96 {
		t.Errorf("saturation = %+v", got)
	}
}

func TestFindSaturation_ABreachWithNoSaturatedResourceNamesTheObjective(t *testing.T) {
	step := healthyStep(100)
	step.Breaches = []string{"time to ACTIVE p95 20m0s > 15m0s"}
	got := FindSaturation(step, nil, 0.85)
	if got == nil || got.Resource != "deploy pipeline (time to ACTIVE)" {
		t.Errorf("saturation = %+v", got)
	}
	if FindSaturation(healthyStep(10), nil, 0.85) != nil {
		t.Error("a healthy step has no saturated resource")
	}
}

// A cluster that was as full before the first app as it is now did not saturate under the
// load: preprod's secrets cluster runs 16 of its 17 pod slots with platform pods alone, and
// named it the first saturated at every step while deploys broke (#970).
func TestFindSaturation_ANumberTheLoadDidNotMoveIsNotTheSaturation(t *testing.T) {
	secrets := ClusterSample{Name: "secrets", CPUAllocatable: 2, CPURequested: 1, MemoryAllocatable: 4, MemoryRequested: 2, PodsAllocatable: 17, PodsRunning: 16}
	baseline := &Sample{Clusters: []ClusterSample{secrets}}
	step := healthyStep(25)
	step.Clusters = append(step.Clusters, secrets)
	step.Breaches = []string{"deploy success rate 0.667 < 0.950 (10 of 15)"}
	got := FindSaturation(step, baseline, 0.85)
	if got == nil || got.Resource != "deploy pipeline (failed deploys)" {
		t.Errorf("saturation = %+v, want the deploy pipeline: secrets did not move from the baseline", got)
	}

	grown := secrets
	grown.PodsRunning, grown.PodsAllocatable = 17, 17
	step.Clusters[len(step.Clusters)-1] = grown
	got = FindSaturation(step, baseline, 0.85)
	if got == nil || got.Cluster != "secrets" || got.Resource != "pod slots" {
		t.Errorf("saturation = %+v, want secrets' pod slots: the load added a pod there", got)
	}
}

func TestClassifyFailure(t *testing.T) {
	for _, tc := range []struct {
		phase, message string
		status         int
		want           string
	}{
		{"create-project", "HTTP 402 projects-exceed-plan", 402, FailurePlanLimit},
		{"submit-build", "HTTP 429", 429, FailureRateLimited},
		{"submit-build", "HTTP 503", 503, FailureAPI5xx},
		{"build", "build failed", 0, FailureBuild},
		{"build", "not within 20m", 0, "build-timeout"},
		{"release", "not within 10m", 0, "release-timeout"},
		{"url", "not within 10m", 0, "url-timeout"},
	} {
		if got := ClassifyFailure(tc.phase, tc.status, tc.message); got != tc.want {
			t.Errorf("ClassifyFailure(%q, %d, %q) = %q, want %q", tc.phase, tc.status, tc.message, got, tc.want)
		}
	}
}
