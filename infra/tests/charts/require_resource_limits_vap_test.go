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
		FailurePolicy   string `yaml:"failurePolicy"`
		MatchConditions []struct {
			Name       string `yaml:"name"`
			Expression string `yaml:"expression"`
		} `yaml:"matchConditions"`
		Validations []struct {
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

// requestBy is the admission request of an operation on a pod by one user.
func requestBy(operation, username string) map[string]any {
	return map[string]any{"request": map[string]any{
		"operation": operation,
		"userInfo":  map[string]any{"username": username},
	}}
}

// The policy holds every pod at its creation, the ones a controller of kube-system creates for a
// Deployment or a Job included, and every update by anyone else. It leaves alone an update the
// control plane makes: the garbage collector and the namespace controller update pods while a
// namespace is deleted, and a policy that refused them on a pod admitted before it existed would
// keep the namespace terminating. The limits it reads cannot change on an update of the pod, so
// the exemption admits nothing the policy would have refused for its own reason.
func TestRequireResourceLimitsLeavesControlPlaneUpdatesAlone(t *testing.T) {
	p := loadLimitsPolicy(t)
	if len(p.Spec.MatchConditions) == 0 {
		t.Fatal("the policy has no matchConditions, so it holds the control plane's updates of a terminating namespace's pods")
	}
	applies := func(request map[string]any) bool {
		for _, c := range p.Spec.MatchConditions {
			if !evalCEL(t, c.Expression, request) {
				return false
			}
		}
		return true
	}
	for _, c := range []struct {
		operation, username string
		want                bool
	}{
		{"CREATE", "system:serviceaccount:kube-system:replicaset-controller", true},
		{"CREATE", "system:serviceaccount:kube-system:job-controller", true},
		{"CREATE", "system:kube-controller-manager", true},
		{"CREATE", "system:serviceaccount:tenant-a:default", true},
		{"UPDATE", "system:serviceaccount:tenant-a:default", true},
		{"UPDATE", "alice@example.com", true},
		{"UPDATE", "system:serviceaccount:kube-system:generic-garbage-collector", false},
		{"UPDATE", "system:serviceaccount:kube-system:namespace-controller", false},
		{"UPDATE", "system:kube-controller-manager", false},
	} {
		if got := applies(requestBy(c.operation, c.username)); got != c.want {
			t.Errorf("%s by %s: the policy applies = %v, want %v", c.operation, c.username, got, c.want)
		}
	}
}
