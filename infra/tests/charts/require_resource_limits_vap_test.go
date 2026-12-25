// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// limitsPolicy is the part of loop-runtime-require-resource-limits these tests read, as the
// base values render it: the values the cells, where tenant pods run, receive.
type limitsPolicy struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		FailurePolicy string `yaml:"failurePolicy"`
		Validations   []struct {
			Expression string `yaml:"expression"`
		} `yaml:"validations"`
	} `yaml:"spec"`
}

func loadLimitsPolicy(t *testing.T) limitsPolicy {
	t.Helper()
	rendered := renderChart(t, publishedChart(t, "loop-runtime-admission-policies"), "ap", nil)
	for _, doc := range strings.Split(rendered, "\n---") {
		var p limitsPolicy
		if err := yaml.Unmarshal([]byte(doc), &p); err != nil {
			continue
		}
		if p.Kind == "ValidatingAdmissionPolicy" && p.Metadata.Name == "loop-runtime-require-resource-limits" {
			if len(p.Spec.Validations) != 2 {
				t.Fatalf("the policy has %d validations, want 2 (containers and init containers)", len(p.Spec.Validations))
			}
			return p
		}
	}
	t.Fatal("the base values render no loop-runtime-require-resource-limits policy")
	return limitsPolicy{}
}

// A tenant pod no limit bounds is refused even when the API server cannot evaluate the
// policy (getloopscale/loop-runtime#674). Every field the expressions read is guarded, so
// Fail never turns an evaluation error into a refusal of a valid pod.
func TestRequireResourceLimitsFailsClosed(t *testing.T) {
	if got := loadLimitsPolicy(t).Spec.FailurePolicy; got != "Fail" {
		t.Errorf("failurePolicy = %q, want Fail", got)
	}
}

func bounded() map[string]any {
	return map[string]any{"resources": map[string]any{"limits": map[string]any{
		"cpu": "500m", "memory": "512Mi", "ephemeral-storage": "1Gi",
	}}}
}

func withoutLimit(name string) map[string]any {
	c := bounded()
	delete(c["resources"].(map[string]any)["limits"].(map[string]any), name)
	return c
}

// The policy admits a pod whose every container and init container limits CPU, memory and
// ephemeral storage, and refuses one that leaves any of them out, the disk included
// (getloopscale/loop-runtime#671).
func TestRequireResourceLimitsCoversCPUMemoryAndDisk(t *testing.T) {
	p := loadLimitsPolicy(t)
	containers, initContainers := p.Spec.Validations[0].Expression, p.Spec.Validations[1].Expression
	admits := func(spec map[string]any) bool {
		vars := map[string]any{"object": map[string]any{"spec": spec}}
		return evalCEL(t, containers, vars) && evalCEL(t, initContainers, vars)
	}

	if !admits(map[string]any{"containers": []any{bounded()}}) {
		t.Error("a pod with every limit is refused")
	}
	if !admits(map[string]any{"containers": []any{bounded()}, "initContainers": []any{bounded()}}) {
		t.Error("a pod with a bounded init container is refused")
	}
	for _, missing := range []string{"cpu", "memory", "ephemeral-storage"} {
		if admits(map[string]any{"containers": []any{withoutLimit(missing)}}) {
			t.Errorf("a container without a %s limit is admitted", missing)
		}
		if admits(map[string]any{"containers": []any{bounded()}, "initContainers": []any{withoutLimit(missing)}}) {
			t.Errorf("an init container without a %s limit is admitted", missing)
		}
	}
	if admits(map[string]any{"containers": []any{map[string]any{}}}) {
		t.Error("a container without resources is admitted")
	}
}
