// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func scaledObjectYAML(min, max int, triggers string) string {
	return "apiVersion: keda.sh/v1alpha1\nkind: ScaledObject\nmetadata: {name: w, namespace: ns}\n" +
		"spec:\n  scaleTargetRef: {name: w}\n" +
		"  minReplicaCount: " + itoa(min) + "\n  maxReplicaCount: " + itoa(max) + "\n  triggers:\n" + triggers
}

func itoa(n int) string { return string(rune('0' + n)) }

// KEDA 2.21.2 writes an HPA whose minimum is at least one: a ScaledObject
// that scales to zero projects minReplicas 1 (GetHPAMinReplicas).
func TestKEDAProjectionNormalizesTheMinimum(t *testing.T) {
	got, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 3,
		"  - type: cpu\n    metricType: Utilization\n    metadata: {value: \"70\"}\n")), nil)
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
	three, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron(3))), nil)
	if err != nil {
		t.Fatal(err)
	}
	five, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron(5))), nil)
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
	if p, err := ProjectScaledObject([]byte(scaledObjectYAML(1, 3, "  - type: kafka\n    metadata: {topic: t}\n")), nil); err == nil {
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
		routes := map[string][]byte{}
		for _, d := range docs {
			if d.Kind == "InterceptorRoute" {
				routes[d.Name] = []byte(d.YAML)
			}
		}
		for _, d := range docs {
			if d.Kind != "ScaledObject" {
				continue
			}
			if _, err := ProjectScaledObject([]byte(d.YAML), routes); err != nil {
				t.Errorf("%s: %s: %v", c.name, d.Name, err)
			}
		}
	}
}

// KEDA 2.21.2 (GetMetricTargetType) gives a cron trigger the metric type its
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
		p, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron(metricType))), nil)
		if err != nil {
			t.Fatalf("metricType %q: %v", metricType, err)
		}
		if len(p.Metrics) != 1 || p.Metrics[0].TargetType != want || p.Metrics[0].Target != "1" {
			t.Errorf("metricType %q: projected %+v, want target type %s with target 1", metricType, p.Metrics, want)
		}
	}
	for _, metricType := range []string{"Utilization", "Average"} {
		if p, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron(metricType))), nil); err == nil {
			t.Errorf("metricType %q: projected %+v, want a refusal", metricType, p)
		}
	}
}

func interceptorRouteYAML(name, metric string) []byte {
	return []byte("apiVersion: http.keda.sh/v1beta1\nkind: InterceptorRoute\nmetadata: {name: " + name + ", namespace: ns}\n" +
		"spec:\n  target: {service: w, port: 8080}\n  scalingMetric:\n" + metric)
}

const externalPush = "  - type: external-push\n    metadata: {scalerAddress: \"keda-add-ons-http-external-scaler.keda:9090\", interceptorRoute: web}\n"

// KEDA 2.21.2 names the metrics of an external scaler s<trigger index>-<name the scaler
// gives> (pkg/scalers/external_scaler.go, buildMetricSpecs), and keda-add-ons-http 0.16.1
// names them http_<route>_concurrency and http_<route>_rate with the route's target values
// (scaler/handlers.go, GetMetricSpec; scaler/naming.go), concurrency first.
func TestExternalPushProjectsTheInterceptorRouteMetrics(t *testing.T) {
	so := []byte(scaledObjectYAML(0, 5, "  - type: cpu\n    metricType: Utilization\n    metadata: {value: \"80\"}\n"+externalPush))
	route := interceptorRouteYAML("web", "    concurrency: {targetValue: 100}\n    requestRate: {targetValue: 20}\n")

	p, err := ProjectScaledObject(so, map[string][]byte{"web": route})
	if err != nil {
		t.Fatal(err)
	}
	// KEDA sorts the HPA's metrics by type, External before Resource (controllers/keda/hpa.go,
	// getScaledObjectMetricSpecs); the projection orders them by type, then name.
	want := []ProjectedMetric{
		{Source: "External", Name: "s1-http_web_concurrency", TargetType: "AverageValue", Target: "100"},
		{Source: "External", Name: "s1-http_web_rate", TargetType: "AverageValue", Target: "20"},
		{Source: "Resource", Name: "cpu", TargetType: "Utilization", Target: "80"},
	}
	if !reflect.DeepEqual(p.Metrics, want) {
		t.Errorf("metrics %+v, want %+v", p.Metrics, want)
	}
}

// Without the route it names, an external-push trigger has no known projection.
func TestExternalPushWithoutItsRouteIsRefused(t *testing.T) {
	so := []byte(scaledObjectYAML(0, 5, externalPush))
	if p, err := ProjectScaledObject(so, nil); err == nil {
		t.Errorf("projected an external-push trigger without its InterceptorRoute: %+v", p)
	}
	other := interceptorRouteYAML("other", "    concurrency: {targetValue: 100}\n")
	if p, err := ProjectScaledObject(so, map[string][]byte{"other": other}); err == nil {
		t.Errorf("projected an external-push trigger with another route: %+v", p)
	}
}

// KEDA 2.21.2 also rewrites a comma in a cron schedule, to Cm (parseCronTimeFormat).
func TestCronProjectionRewritesACommaInTheSchedule(t *testing.T) {
	cron := "  - type: cron\n    metadata: {timezone: Etc/UTC, start: \"0 8,12 * * *\", end: \"0 18 * * *\", desiredReplicas: \"3\"}\n"
	p, err := ProjectScaledObject([]byte(scaledObjectYAML(0, 5, cron)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "s0-cron-Etc-UTC-08Cm12xxx-018xxx"; len(p.Metrics) != 1 || p.Metrics[0].Name != want {
		t.Errorf("cron metric %+v, want name %s", p.Metrics, want)
	}
}

// KEDA 2.18 removed a resource trigger's metadata.type; 2.21.2 refuses to build the scaler
// that sets it (pkg/scalers/cpu_memory_scaler.go and scalersconfig/typed_config.go, setValue),
// and with it every scaler of the ScaledObject. The projection refuses it too.
func TestResourceTriggerWithMetadataTypeIsRefused(t *testing.T) {
	_, err := ProjectScaledObject([]byte(scaledObjectYAML(1, 3,
		"  - type: cpu\n    metadata: {type: Utilization, value: \"70\"}\n")), nil)
	if err == nil || !strings.Contains(err.Error(), "metadata.type") {
		t.Fatalf("a cpu trigger with metadata.type: %v, want a refusal that names metadata.type", err)
	}
}
