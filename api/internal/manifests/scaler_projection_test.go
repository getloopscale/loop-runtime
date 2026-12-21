// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"reflect"
	"slices"
	"testing"
)

func scaledObjectYAML(min, max int, triggers string) string {
	return "apiVersion: keda.sh/v1alpha1\nkind: ScaledObject\nmetadata: {name: w, namespace: ns}\n" +
		"spec:\n  scaleTargetRef: {name: w}\n" +
		"  minReplicaCount: " + itoa(min) + "\n  maxReplicaCount: " + itoa(max) + "\n  triggers:\n" + triggers
}

func itoa(n int) string { return string(rune('0' + n)) }

// KEDA 2.16.1 writes an HPA whose minimum is at least one: a ScaledObject
// that scales to zero projects minReplicas 1 (GetHPAMinReplicas).
func TestKEDAProjectionNormalizesTheMinimum(t *testing.T) {
	got, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 3,
		"  - type: cpu\n    metricType: Utilization\n    metadata: {value: \"70\"}\n")))
	if err != nil {
		t.Fatal(err)
	}
	want := HPAProjection{MinReplicas: 1, MaxReplicas: 3, Metrics: []ProjectedMetric{
		{Source: "Resource", Name: "cpu", TargetType: "Utilization", Target: "70"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("projection = %+v, want %+v", got, want)
	}
}

// The cron scaler's desiredReplicas reaches the metric value, never the HPA:
// two ScaledObjects that differ only in it project the same HPA. The HPA
// therefore cannot tell that a new configuration was processed, and the
// ScaledObject's health also requires the applied spec and the scaler's
// activity.
func TestCronDesiredReplicasLeavesTheHPAProjectionUnchanged(t *testing.T) {
	cron := func(desired int) string {
		return "  - type: cron\n    metadata: {timezone: Etc/UTC, start: \"0 8 * * *\", end: \"0 18 * * *\", desiredReplicas: \"" + itoa(desired) + "\"}\n"
	}
	three, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron(3))))
	if err != nil {
		t.Fatal(err)
	}
	five, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron(5))))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(three, five) {
		t.Fatalf("desiredReplicas changed the HPA projection: %+v and %+v", three, five)
	}
	want := ProjectedMetric{Source: "External", Name: "s0-cron-Etc-UTC-08xxx-018xxx", TargetType: "AverageValue", Target: "1"}
	if len(three.Metrics) != 1 || three.Metrics[0] != want {
		t.Errorf("cron metric = %+v, want %+v", three.Metrics, want)
	}
	evidence := HealthEvidenceFor(HealthScaledObjectReady)
	for _, e := range []HealthEvidence{EvidenceAppliedSpecMatches, EvidenceActivityMatchesSource} {
		if !slices.Contains(evidence, e) {
			t.Errorf("ScaledObject health does not require %s, so a change the HPA does not show goes unchecked", e)
		}
	}
}

// A trigger whose projection the platform does not know is refused, so the
// health check never compares against a guess.
func TestKEDAProjectionRefusesAnUnknownTrigger(t *testing.T) {
	if p, err := ProjectScaledObject([]byte(scaledObjectYAML(1, 3, "  - type: kafka\n    metadata: {topic: t}\n"))); err == nil {
		t.Errorf("projected an unknown trigger: %+v", p)
	}
}

// Every ScaledObject the renderer emits has a known projection.
func TestEveryRenderedScaledObjectProjects(t *testing.T) {
	for _, c := range renderCombinations() {
		docs, err := RenderDocs(c.input)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range docs {
			if d.Kind != "ScaledObject" {
				continue
			}
			if _, err := ProjectScaledObject([]byte(d.YAML)); err != nil {
				t.Errorf("%s: %s: %v", c.name, d.Name, err)
			}
		}
	}
}

// KEDA 2.16.1 (GetMetricTargetType) gives a cron trigger the metric type its
// metricType field names, AverageValue when the field is absent, and refuses
// Utilization; the HPA accepts no other type.
func TestCronProjectionKeepsTheTriggersMetricType(t *testing.T) {
	cron := func(metricType string) string {
		field := ""
		if metricType != "" {
			field = "    metricType: " + metricType + "\n"
		}
		return "  - type: cron\n" + field + "    metadata: {timezone: Etc/UTC, start: \"0 8 * * *\", end: \"0 18 * * *\", desiredReplicas: \"3\"}\n"
	}
	for metricType, want := range map[string]string{"": "AverageValue", "AverageValue": "AverageValue", "Value": "Value"} {
		p, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron(metricType))))
		if err != nil {
			t.Fatalf("metricType %q: %v", metricType, err)
		}
		if len(p.Metrics) != 1 || p.Metrics[0].TargetType != want || p.Metrics[0].Target != "1" {
			t.Errorf("metricType %q: projected %+v, want target type %s with target 1", metricType, p.Metrics, want)
		}
	}
	for _, metricType := range []string{"Utilization", "Average"} {
		if p, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron(metricType)))); err == nil {
			t.Errorf("metricType %q: projected %+v, want a refusal", metricType, p)
		}
	}
}
