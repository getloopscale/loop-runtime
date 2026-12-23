// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

// The weighted object publishes a step only when it is exactly what the operator writes for
// that step: anything added, dropped or moved makes its distribution unknown, which Next
// treats as a loss.
func TestWeightedObjectPublishesAStepOnlyAsWritten(t *testing.T) {
	c := &Canary{Promotion: Promotion{Namespace: "app", Name: "web", Confirmed: "srv-r1", Candidate: "srv-r2", Port: 80}}
	written := func(step int) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{}}
		c.setWeights(obj, step)
		return obj
	}
	for step := range Steps {
		if got := c.stepOf(written(step)); got != step {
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
		{"weights of no step", func(o *unstructured.Unstructured) { services(o)[1].(map[string]any)["weight"] = int64(30) }},
		{"weights that do not add up", func(o *unstructured.Unstructured) { services(o)[0].(map[string]any)["weight"] = int64(100) }},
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
		if got := c.stepOf(obj); got != -1 {
			t.Errorf("%s: the object reads as step %d, want none", tc.name, got)
		}
	}
}

// The state's key is a valid key of the ConfigMap that holds the barrier record.
func TestStateKeyIsAConfigMapKey(t *testing.T) {
	c := &Canary{Promotion: Promotion{Namespace: "canary-8287fb9e", Name: "web"}}
	if errs := validation.IsConfigMapKey(c.key()); len(errs) != 0 {
		t.Fatalf("key %q is not a ConfigMap key: %v", c.key(), errs)
	}
}
