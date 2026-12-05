// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// A data-plane service scales its request-serving process on CPU when the environment
// asks for it. The workers keep the fixed count: what they do is paced by a queue, which
// CPU does not measure.

const autoscalingValues = dataPlaneValues + `
autoscaling:
  enabled: true
  minReplicas: 2
  maxReplicas: 5
  targetCPUUtilizationPercentage: 75
`

func TestDataPlaneService_NoAutoscalerUnlessEnabled(t *testing.T) {
	docs := renderDataPlane(t, dataPlaneValues)
	for _, d := range docs {
		if d.obj.Kind == "HorizontalPodAutoscaler" {
			t.Errorf("rendered HorizontalPodAutoscaler %q with autoscaling off", d.obj.Metadata.Name)
		}
	}
	app := findDoc(t, docs, "Deployment", "loop-runtime-memory")
	if got := app.obj.Spec["replicas"]; got != 1 {
		t.Errorf("app replicas = %v, want the fixed replicaCount 1", got)
	}
}

func TestDataPlaneService_AutoscalerTargetsTheAppDeployment(t *testing.T) {
	docs := renderDataPlane(t, autoscalingValues)
	hpa := findDoc(t, docs, "HorizontalPodAutoscaler", "loop-runtime-memory")

	if got := dig(hpa.obj.Spec, "scaleTargetRef", "kind"); got != "Deployment" {
		t.Errorf("scaleTargetRef.kind = %v, want Deployment", got)
	}
	if got := dig(hpa.obj.Spec, "scaleTargetRef", "name"); got != "loop-runtime-memory" {
		t.Errorf("scaleTargetRef.name = %v, want loop-runtime-memory", got)
	}
	if got := hpa.obj.Spec["minReplicas"]; got != 2 {
		t.Errorf("minReplicas = %v, want 2", got)
	}
	if got := hpa.obj.Spec["maxReplicas"]; got != 5 {
		t.Errorf("maxReplicas = %v, want 5", got)
	}
	metrics, _ := hpa.obj.Spec["metrics"].([]any)
	if len(metrics) != 1 {
		t.Fatalf("metrics = %v, want exactly one", hpa.obj.Spec["metrics"])
	}
	if got := dig(metrics[0], "resource", "name"); got != "cpu" {
		t.Errorf("metric resource = %v, want cpu", got)
	}
	if got := dig(metrics[0], "resource", "target", "averageUtilization"); got != 75 {
		t.Errorf("averageUtilization = %v, want 75", got)
	}
}

// With an autoscaler the Deployment must not state a count: each upgrade would otherwise
// put the service back to it, against what the autoscaler decided.
func TestDataPlaneService_AutoscaledAppLeavesReplicasToTheAutoscaler(t *testing.T) {
	docs := renderDataPlane(t, autoscalingValues)
	app := findDoc(t, docs, "Deployment", "loop-runtime-memory")
	if got, ok := app.obj.Spec["replicas"]; ok {
		t.Errorf("app Deployment states replicas = %v next to an autoscaler", got)
	}
}

func TestDataPlaneService_WorkersAreNotAutoscaled(t *testing.T) {
	docs := renderDataPlane(t, autoscalingValues)
	worker := findDoc(t, docs, "Deployment", "loop-runtime-memory-worker")
	if got := worker.obj.Spec["replicas"]; got != 1 {
		t.Errorf("worker replicas = %v, want the fixed replicaCount 1", got)
	}
	for _, d := range docs {
		if d.obj.Kind == "HorizontalPodAutoscaler" && d.obj.Metadata.Name != "loop-runtime-memory" {
			t.Errorf("rendered HorizontalPodAutoscaler %q: only the app is autoscaled", d.obj.Metadata.Name)
		}
	}
}

func TestDataPlaneService_AutoscalerRefusesMaxBelowMin(t *testing.T) {
	values := dataPlaneValues + `
autoscaling:
  enabled: true
  minReplicas: 4
  maxReplicas: 2
`
	_, err := renderDataPlaneE(t, values)
	if err == nil {
		t.Fatal("rendered with maxReplicas below minReplicas, want a refusal")
	}
	if !strings.Contains(err.Error(), "autoscaling.maxReplicas") {
		t.Errorf("error does not name the value at fault: %v", err)
	}
}

// Utilization is a share of the CPU request, so without one the autoscaler has nothing
// to compare usage with and never scales. The null is how an environment removes the
// chart's default request.
func TestDataPlaneService_AutoscalerRefusesAMissingCPURequest(t *testing.T) {
	values := autoscalingValues + `
resources:
  requests: { cpu: null, memory: 256Mi }
  limits: { memory: 1Gi }
`
	_, err := renderDataPlaneE(t, values)
	if err == nil {
		t.Fatal("rendered an autoscaler on CPU without a CPU request, want a refusal")
	}
	if !strings.Contains(err.Error(), "resources.requests.cpu") {
		t.Errorf("error does not name the value at fault: %v", err)
	}
}
