// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// kindsOf returns the documents of rendered by kind.
func kindsOf(t *testing.T, rendered string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, doc := range splitDocs(rendered) {
		var resource struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &resource); err != nil {
			t.Fatalf("a rendered document is not YAML: %v", err)
		}
		out[resource.Kind] = append(out[resource.Kind], doc)
	}
	return out
}

// Without progressive delivery, one chain scales an autoscaled workload in every mode: its
// canonical ScaledObject, named after the Deployment and targeting it, from which KEDA derives
// the HPA. The renderer emits no HPA of its own, so a mode change is a new configuration of the
// same ScaledObject (the chain admission of operators/internal/scalebounds refuses anything
// else).
func TestDirectAutoscalingIsOnlyTheCanonicalScaledObject(t *testing.T) {
	for _, c := range []struct {
		name     string
		app      AppManifestInput
		min, max int
		// triggers are the utilization targets, by resource, in order.
		triggers []string
	}{
		{"server with cpu and memory", AppManifestInput{Name: "api", Type: ServiceTypeServer, Port: 8080,
			Autoscaling: &AutoscalingConfig{MinReplicas: 2, MaxReplicas: 5, TargetCPU: 75, TargetMemory: 80}}, 2, 5, []string{"cpu=75", "memory=80"}},
		{"worker", AppManifestInput{Name: "jobs", Type: ServiceTypeWorker,
			Autoscaling: &AutoscalingConfig{MinReplicas: 1, MaxReplicas: 4, TargetCPU: 70}}, 1, 4, []string{"cpu=70"}},
		{"autoscaling with every default", AppManifestInput{Name: "api", Type: ServiceTypeServer, Port: 8080,
			Autoscaling: &AutoscalingConfig{}}, 1, 3, []string{"cpu=80"}},
		{"scale to zero", AppManifestInput{Name: "api", Type: ServiceTypeServer, Port: 8080,
			Autoscaling: &AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3}}, 0, 3, []string{"cpu=80"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			input := baseInput()
			c.app.ImageRef = "reg:5000/acme/webapp:abc123"
			input.Apps = []AppManifestInput{c.app}
			rendered := mustRender(t, input)
			kinds := kindsOf(t, rendered)
			if n := len(kinds["HorizontalPodAutoscaler"]); n != 0 {
				t.Fatalf("the renderer emits %d HPA of its own; KEDA derives the only HPA", n)
			}
			if n := len(kinds["ScaledObject"]); n != 1 {
				t.Fatalf("%d ScaledObjects, want the canonical one", n)
			}
			so := parseScaledObject(t, rendered)
			target := resourceName(input.ProjectID, c.app.Name)
			if so.Metadata.Name != target+"-scaledobject" {
				t.Errorf("ScaledObject %q, want the canonical name %q", so.Metadata.Name, target+"-scaledobject")
			}
			ref := so.Spec.ScaleTargetRef
			if ref.Name != target || (ref.Kind != "" && ref.Kind != "Deployment") || (ref.APIVersion != "" && ref.APIVersion != "apps/v1") {
				t.Errorf("the ScaledObject targets %+v, want deployment %s", ref, target)
			}
			if so.Spec.MinReplicaCount != c.min || so.Spec.MaxReplicaCount != c.max {
				t.Errorf("bounds %d..%d, want %d..%d", so.Spec.MinReplicaCount, so.Spec.MaxReplicaCount, c.min, c.max)
			}
			var got []string
			for _, tr := range so.Spec.Triggers {
				if tr.Metadata["type"] != "Utilization" {
					t.Errorf("trigger %s measures %q, want Utilization", tr.Type, tr.Metadata["type"])
				}
				got = append(got, tr.Type+"="+tr.Metadata["value"])
			}
			if len(got) != len(c.triggers) {
				t.Fatalf("triggers %v, want %v", got, c.triggers)
			}
			for i := range got {
				if got[i] != c.triggers[i] {
					t.Fatalf("triggers %v, want %v", got, c.triggers)
				}
			}
			if _, ok := so.Metadata.Annotations["scaledobject.keda.sh/transfer-hpa-ownership"]; ok {
				t.Error("the ScaledObject takes over an HPA; there is none to take over")
			}
		})
	}
}

// The boundary until the canary pull requests of #1071 replace the Argo Rollout: with
// progressive delivery the renderer still emits the Rollout, and its autoscaler targets the
// Rollout (an HPA of its own when the minimum is above zero, a ScaledObject that takes the
// Rollout's HPA over to scale to zero). The chain admission refuses those objects, so the
// guards are not registered in a cell before then (#1160). When the canary removes the
// Rollout, this test changes with it.
func TestProgressiveDeliveryKeepsTheRolloutUntilTheCanary(t *testing.T) {
	render := func(scaling *AutoscalingConfig) map[string][]string {
		input := baseInput()
		input.ProgressiveDelivery = true
		input.Apps = []AppManifestInput{{Name: "api", Type: ServiceTypeServer, Port: 8080,
			ImageRef: "reg:5000/acme/webapp:abc123", Autoscaling: scaling}}
		return kindsOf(t, mustRender(t, input))
	}
	autoscaled := render(&AutoscalingConfig{MinReplicas: 2, MaxReplicas: 5, TargetCPU: 75})
	if len(autoscaled["Rollout"]) != 1 || len(autoscaled["Deployment"]) != 0 {
		t.Fatalf("progressive delivery renders %d Rollouts and %d Deployments, want the Rollout alone",
			len(autoscaled["Rollout"]), len(autoscaled["Deployment"]))
	}
	if len(autoscaled["HorizontalPodAutoscaler"]) != 1 || len(autoscaled["ScaledObject"]) != 0 {
		t.Fatalf("an autoscaled Rollout has %d HPAs and %d ScaledObjects, want its own HPA",
			len(autoscaled["HorizontalPodAutoscaler"]), len(autoscaled["ScaledObject"]))
	}
	var hpa k8sHPA
	if err := sigsyaml.Unmarshal([]byte(autoscaled["HorizontalPodAutoscaler"][0]), &hpa); err != nil {
		t.Fatal(err)
	}
	if hpa.Spec.ScaleTargetRef.Kind != "Rollout" || hpa.Spec.ScaleTargetRef.APIVersion != "argoproj.io/v1alpha1" || hpa.Spec.ScaleTargetRef.Name != "webapp-api" {
		t.Errorf("the HPA targets %+v, want the Rollout", hpa.Spec.ScaleTargetRef)
	}

	zero := render(&AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3})
	if len(zero["Rollout"]) != 1 || len(zero["Deployment"]) != 0 {
		t.Fatalf("progressive delivery to zero renders %d Rollouts and %d Deployments, want the Rollout alone",
			len(zero["Rollout"]), len(zero["Deployment"]))
	}
	if len(zero["HTTPScaledObject"]) != 1 {
		t.Errorf("a server that scales to zero has %d HTTPScaledObjects, want 1", len(zero["HTTPScaledObject"]))
	}
	if len(zero["ScaledObject"]) != 1 || len(zero["HorizontalPodAutoscaler"]) != 0 {
		t.Fatalf("a Rollout that scales to zero has %d ScaledObjects and %d HPAs, want one ScaledObject",
			len(zero["ScaledObject"]), len(zero["HorizontalPodAutoscaler"]))
	}
	var so kedaScaledObject
	if err := sigsyaml.Unmarshal([]byte(zero["ScaledObject"][0]), &so); err != nil {
		t.Fatal(err)
	}
	if so.Spec.ScaleTargetRef.Kind != "Rollout" || so.Spec.ScaleTargetRef.APIVersion != "argoproj.io/v1alpha1" ||
		so.Spec.ScaleTargetRef.Name != "webapp-api" || so.Spec.MinReplicaCount != 0 ||
		so.Metadata.Annotations["scaledobject.keda.sh/transfer-hpa-ownership"] != "true" {
		t.Errorf("the ScaledObject targets %+v with annotations %v, want the Rollout and the HPA handover",
			so.Spec.ScaleTargetRef, so.Metadata.Annotations)
	}
}

// KEDA copies the name of a ScaledObject into a label value, 63 characters at most. The render
// of an app whose ScaledObject name would be longer fails and says how much to shorten, rather
// than emit a ScaledObject KEDA never reconciles; one character less renders.
func TestScaledObjectNameFitsKEDALabel(t *testing.T) {
	render := func(appName string) ([]K8sDoc, error) {
		input := baseInput()
		input.Apps = []AppManifestInput{{Name: appName, Type: ServiceTypeWorker, ImageRef: "reg:5000/acme/webapp:abc123",
			Autoscaling: &AutoscalingConfig{MinReplicas: 1, MaxReplicas: 4}}}
		return RenderDocs(input)
	}
	// "webapp-" and "-scaledobject" take 20 characters.
	fits := strings.Repeat("a", 63-20)
	if _, err := render(fits); err != nil {
		t.Fatalf("a ScaledObject name of 63 characters: %v", err)
	}
	_, err := render(fits + "b")
	if err == nil || !strings.Contains(err.Error(), "KEDA reconciles at most 63; shorten the app or project name by 1") {
		t.Fatalf("a ScaledObject name of 64 characters: %v, want the render to fail with what to shorten", err)
	}
}
