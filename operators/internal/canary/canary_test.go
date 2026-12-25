// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The weighted object publishes a step only when it is exactly what the operator writes for
// that step: anything added, dropped or moved makes its distribution unknown, which Next
// treats as a loss.
func TestWeightedObjectPublishesAStepOnlyAsWritten(t *testing.T) {
	c := &Canary{Promotion: Promotion{Namespace: "app", Name: "web", Confirmed: "srv-r1", Candidate: "srv-r2", Port: 80, Steps: testSteps}}
	written := func(step int) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{}}
		c.setWeights(obj, step, 2)
		return obj
	}
	for step := range testSteps {
		if got := c.stepOf(written(step), 2); got != step {
			t.Errorf("the object written for step %d reads as step %d", step, got)
		}
	}
	services := func(obj *unstructured.Unstructured) []any {
		return obj.Object["spec"].(map[string]any)["weighted"].(map[string]any)["services"].([]any)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*unstructured.Unstructured)
	}{
		{"weights of no step", func(o *unstructured.Unstructured) { services(o)[1].(map[string]any)["weight"] = int64(60) }},
		{"weights that do not add up", func(o *unstructured.Unstructured) { services(o)[0].(map[string]any)["weight"] = int64(200) }},
		{"another port", func(o *unstructured.Unstructured) { services(o)[1].(map[string]any)["port"] = int64(8080) }},
		{"another Service", func(o *unstructured.Unstructured) { services(o)[1].(map[string]any)["name"] = "srv-r3" }},
		{"a third service", func(o *unstructured.Unstructured) {
			o.Object["spec"].(map[string]any)["weighted"].(map[string]any)["services"] = append(services(o), map[string]any{"name": "srv-r3", "port": int64(80), "weight": int64(0)})
		}},
		{"a field on a service", func(o *unstructured.Unstructured) { services(o)[1].(map[string]any)["namespace"] = "other" }},
		{"a sticky cookie", func(o *unstructured.Unstructured) {
			o.Object["spec"].(map[string]any)["weighted"].(map[string]any)["sticky"] = map[string]any{"cookie": map[string]any{}}
		}},
		{"a mirror", func(o *unstructured.Unstructured) { o.Object["spec"].(map[string]any)["mirroring"] = map[string]any{} }},
		{"no spec", func(o *unstructured.Unstructured) { delete(o.Object, "spec") }},
	} {
		obj := written(1)
		tc.mutate(obj)
		if got := c.stepOf(obj, 2); got != -1 {
			t.Errorf("%s: the object reads as step %d, want none", tc.name, got)
		}
	}
}

// The weights of a step are its percentages times the generation: the split is the step's in
// every generation, and an object written in another generation, which a lagging router may
// still serve, never reads as a step of this one.
func TestWeightsTellTheGenerationsApart(t *testing.T) {
	c := &Canary{Promotion: Promotion{Namespace: "app", Name: "web", Confirmed: "srv-r1", Candidate: "srv-r2", Port: 80, Steps: testSteps}}
	for step := range testSteps {
		w := c.Promotion.Weights(step, 3)
		if total := w["srv-r1"] + w["srv-r2"]; total != 300 || w["srv-r2"]*100 != testSteps[step]*total {
			t.Errorf("step %d of generation 3 weighs %v, want the step's split", step, w)
		}
		obj := &unstructured.Unstructured{Object: map[string]any{}}
		c.setWeights(obj, step, 2)
		if got := c.stepOf(obj, 3); got != -1 {
			t.Errorf("step %d written in generation 2 reads as step %d in generation 3", step, got)
		}
	}
}

// testSteps are the steps of the promotions of these tests: the API's default.
var testSteps = []int64{0, 20, 50, 100}

// testLast is the index of their last step.
var testLast = len(testSteps) - 1
