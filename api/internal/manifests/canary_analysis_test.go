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

// One measurement of the canary analysis. No sample is no evidence: an empty
// vector (no series yet) and NaN (series with no traffic) leave the
// measurement Inconclusive, which pauses the rollout, and never pass it. A
// canary below 90% successful responses fails, from 95% up it passes, and in
// between it pauses.
func TestCanaryAnalysisDecidesEachMeasurement(t *testing.T) {
	m := canaryMetric(t)
	cases := []struct {
		name   string
		result []float64
		want   string
	}{
		{"no series yet", []float64{}, "Inconclusive"},
		{"no traffic (0/0)", []float64{math.NaN()}, "Inconclusive"},
		{"all requests failed", []float64{0}, "Failed"},
		{"below failure threshold", []float64{0.89}, "Failed"},
		{"at failure threshold", []float64{0.90}, "Inconclusive"},
		{"between thresholds", []float64{0.92}, "Inconclusive"},
		{"at success threshold", []float64{0.95}, "Successful"},
		{"healthy", []float64{0.99}, "Successful"},
	}
	for _, c := range cases {
		if got := rolloutsPhase(t, m, c.result); got != c.want {
			t.Errorf("%s %v: %s, want %s", c.name, c.result, got, c.want)
		}
	}
}

// rolloutsRun decides a whole analysis run the way the Argo Rollouts v1.7.2
// controller does (analysis/analysis.go: the counters each completed
// measurement moves, then assessMetricFailureInconclusiveOrError and the count
// check of assessMetricStatus), feeding one measurement per result until the
// metric completes.
func rolloutsRun(t *testing.T, m analysisTemplateMetric, results [][]float64) string {
	t.Helper()
	consecutiveErrorLimit := int32(4) // Rollouts' default when unset
	if m.ConsecutiveErrorLimit > 0 {
		consecutiveErrorLimit = int32(m.ConsecutiveErrorLimit)
	}
	var count, failed, inconclusive, consecutiveError int32
	for _, r := range results {
		switch rolloutsPhase(t, m, r) {
		case "Successful":
			count++
			consecutiveError = 0
		case "Failed":
			failed++
			count++
			consecutiveError = 0
		case "Inconclusive":
			inconclusive++
			count++
			consecutiveError = 0
		case "Error":
			consecutiveError++
		}
		phase := ""
		if m.FailureLimit != nil && failed > *m.FailureLimit || m.FailureLimit == nil && failed > 0 {
			phase = "Failed"
		}
		if inconclusive > 0 { // inconclusiveLimit unset
			phase = "Inconclusive"
		}
		if consecutiveError > consecutiveErrorLimit {
			phase = "Error"
		}
		if phase != "" {
			return phase
		}
		if m.Count > 0 && count >= int32(m.Count) {
			return "Successful"
		}
	}
	return "Running"
}

// Three measurements at 50% fail the run. With failureLimit 3 and count 3,
// Rollouts counted three failures as no more than the limit and passed the run
// at the count.
func TestCanaryAnalysisRejectsFailingRun(t *testing.T) {
	m := canaryMetric(t)
	if got := rolloutsRun(t, m, [][]float64{{0.50}, {0.50}, {0.50}}); got != "Failed" {
		t.Errorf("three measurements at 0.50: run %s, want Failed", got)
	}
	if got := rolloutsRun(t, m, [][]float64{{0.99}, {0.99}, {0.99}}); got != "Successful" {
		t.Errorf("three measurements at 0.99: run %s, want Successful", got)
	}
}

func canaryMetric(t *testing.T) analysisTemplateMetric {
	t.Helper()
	input := rolloutBaseInput()
	input.PrometheusAddress = "http://prom.example:9090"
	return buildAnalysisTemplate(scopeFor(t, input), input.Apps[0], input.Apps[0].Port).Spec.Metrics[0]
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
