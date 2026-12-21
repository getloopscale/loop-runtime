// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/antonmedv/expr"
)

// rolloutsPhase decides one measurement the way Argo Rollouts v1.7.2 does
// (utils/evaluate/evaluate.go, EvaluateResult and EvalCondition): each
// condition is an expr program over `result` with isNaN among its functions;
// a failure condition that holds fails the measurement, a success condition
// that holds passes it, and neither leaves it Inconclusive, which pauses the
// rollout. An evaluation error is the Error phase.
func rolloutsPhase(t *testing.T, m analysisTemplateMetric, result []float64) string {
	t.Helper()
	eval := func(condition string) (bool, error) {
		env := map[string]any{"result": result, "isNaN": math.IsNaN}
		program, err := expr.Compile(condition, expr.Env(env))
		if err != nil {
			return false, err
		}
		out, err := expr.Run(program, env)
		if err != nil {
			return false, err
		}
		b, ok := out.(bool)
		if !ok {
			t.Fatalf("condition %q returned %T", condition, out)
		}
		return b, nil
	}
	success, err := eval(m.SuccessCondition)
	if err != nil {
		return "Error"
	}
	failure, err := eval(m.FailureCondition)
	if err != nil {
		return "Error"
	}
	switch {
	case failure:
		return "Failed"
	case success:
		return "Successful"
	}
	return "Inconclusive"
}

// The canary analysis passes a canary that has served no request yet (EC-3):
// Prometheus answers an empty vector before Traefik has a series for the
// canary and NaN (0/0) when the series exist with no traffic. It fails a
// canary below 90% successful responses and pauses between 90% and 95%.
func TestCanaryAnalysisDecidesEachMeasurement(t *testing.T) {
	input := rolloutBaseInput()
	input.PrometheusAddress = "http://prom.example:9090"
	m := buildAnalysisTemplate(scopeFor(t, input), input.Apps[0], input.Apps[0].Port).Spec.Metrics[0]
	cases := []struct {
		name   string
		result []float64
		want   string
	}{
		{"no series yet", []float64{}, "Successful"},
		{"no traffic (0/0)", []float64{math.NaN()}, "Successful"},
		{"healthy", []float64{0.99}, "Successful"},
		{"at the success threshold", []float64{0.95}, "Successful"},
		{"between the thresholds", []float64{0.92}, "Inconclusive"},
		{"failing", []float64{0.5}, "Failed"},
	}
	for _, c := range cases {
		if got := rolloutsPhase(t, m, c.result); got != c.want {
			t.Errorf("%s %v: %s, want %s", c.name, c.result, got, c.want)
		}
	}
}

// Every field of the metric exists in the AnalysisTemplate CRD of Argo
// Rollouts v1.7.2, which the cells run (the metric properties of
// manifests/crds/analysis-template-crd.yaml at that tag). The API server prunes an unknown
// field of a structural CRD without an error, so a field Rollouts does not
// know is configuration that silently never applies.
func TestCanaryAnalysisUsesOnlyFieldsRolloutsKnows(t *testing.T) {
	known := map[string]bool{
		"name": true, "interval": true, "initialDelay": true, "count": true,
		"successCondition": true, "failureCondition": true, "failureLimit": true,
		"inconclusiveLimit": true, "consecutiveErrorLimit": true, "provider": true,
		"consecutiveSuccessLimit": true,
	}
	input := rolloutBaseInput()
	input.PrometheusAddress = "http://prom.example:9090"
	b, err := json.Marshal(buildAnalysisTemplate(scopeFor(t, input), input.Apps[0], input.Apps[0].Port).Spec.Metrics[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatal(err)
	}
	for f := range fields {
		if !known[f] {
			t.Errorf("metric field %q is not in the Argo Rollouts v1.7.2 AnalysisTemplate schema", f)
		}
	}
}
