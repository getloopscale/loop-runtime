// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The cell operator may create and delete namespaces only to collect a gone environment
// namespace (#1202): the rendered policy lets through only a namespace marked for cleanup,
// never one with the environment's label, and the chart grants nothing broader.
func TestCellOperatorCreatesAndDeletesOnlyNamespacesMarkedForCleanup(t *testing.T) {
	chart := publishedChart(t, "loop-runtime-admission-policies")
	rendered := renderChart(t, chart, "ap", nil)
	var expr string
	for _, doc := range strings.Split(rendered, "\n---") {
		var v vapDoc
		if yaml.Unmarshal([]byte(doc), &v) != nil || v.Kind != "ValidatingAdmissionPolicy" || v.Metadata.Name != "loop-runtime-cell-operator-cleanup-namespaces" {
			continue
		}
		if len(v.Spec.Validations) == 1 {
			expr = v.Spec.Validations[0].Expression
		}
	}
	if expr == "" {
		t.Fatal("the chart renders no policy loop-runtime-cell-operator-cleanup-namespaces with one validation")
	}
	ns := func(labels map[string]any) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": "n", "labels": labels}}
	}
	cleanup := map[string]any{"barrier.runtime.getloopscale.com/cleanup": "env"}
	both := map[string]any{"barrier.runtime.getloopscale.com/cleanup": "env", "runtime.getloopscale.com/environment": "env"}
	environment := map[string]any{"runtime.getloopscale.com/environment": "env"}
	delivery := map[string]any{"barrier.runtime.getloopscale.com/cleanup": "env", "runtime.getloopscale.com/delivery-namespace": "true"}
	// A delivery namespace of an environment the cell retires: the labels admit its DELETE,
	// and loop-runtime-cell-operator-retired-namespaces holds it to a tombstone.
	retired := map[string]any{"runtime.getloopscale.com/environment": "env", "runtime.getloopscale.com/delivery-namespace": "true"}
	for _, tc := range []struct {
		name   string
		op     string
		labels map[string]any
		want   bool
	}{
		{"create marked for cleanup", "CREATE", cleanup, true},
		{"delete marked for cleanup", "DELETE", cleanup, true},
		{"create of an environment", "CREATE", environment, false},
		{"delete of an environment", "DELETE", environment, false},
		{"create with both labels", "CREATE", both, false},
		{"create with the delivery label", "CREATE", delivery, false},
		{"delete with the delivery label", "DELETE", delivery, false},
		{"delete of a delivery namespace of an environment", "DELETE", retired, true},
		{"create of a delivery namespace of an environment", "CREATE", retired, false},
		{"create unlabeled", "CREATE", map[string]any{}, false},
		{"delete unlabeled", "DELETE", map[string]any{}, false},
	} {
		vars := map[string]any{"request": map[string]any{"operation": tc.op}, "object": nil, "oldObject": nil}
		if tc.op == "CREATE" {
			vars["object"] = ns(tc.labels)
		} else {
			vars["oldObject"] = ns(tc.labels)
		}
		if got := evalCEL(t, expr, vars); got != tc.want {
			t.Errorf("%s: admitted %v, want %v", tc.name, got, tc.want)
		}
	}
}
