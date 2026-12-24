// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"slices"
	"testing"

	"github.com/google/cel-go/cel"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// The finalizers registration is chosen by what the UPDATE does, not by where (#1323): its
// match conditions hold for every UPDATE that holds some finalizer more times than before,
// through the object or any subresource, outside the exempt namespaces, and for no other.
// The conditions are evaluated as CEL, as the API server does, on the request's variables.
func TestFinalizerConditionsDecideOnWhatTheUpdateDoes(t *testing.T) {
	url := "https://cleanup.invalid/cleanup"
	exempt := barrier.ExemptNamespaces("loop-runtime-system", "cell-infra")
	hooks := barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &url}, "loop-runtime-operator", exempt)
	i := slices.IndexFunc(hooks, func(h admissionregistrationv1.ValidatingWebhook) bool {
		return h.Name == "finalizers."+barrier.CleanupWebhookName
	})
	if i < 0 {
		t.Fatalf("no registration finalizers.%s", barrier.CleanupWebhookName)
	}
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType), cel.Variable("request", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	var programs []cel.Program
	for _, c := range hooks[i].MatchConditions {
		ast, iss := env.Compile(c.Expression)
		if iss.Err() != nil {
			t.Fatalf("condition %s: %v", c.Name, iss.Err())
		}
		p, err := env.Program(ast)
		if err != nil {
			t.Fatalf("condition %s: %v", c.Name, err)
		}
		programs = append(programs, p)
	}
	withFinalizers := func(f ...string) map[string]any {
		meta := map[string]any{"name": "left"}
		if f != nil {
			list := make([]any, len(f))
			for i, s := range f {
				list[i] = s
			}
			meta["finalizers"] = list
		}
		return map[string]any{"metadata": meta}
	}
	sent := func(namespace, subResource string, old, obj map[string]any) bool {
		t.Helper()
		vars := map[string]any{"object": obj, "oldObject": old,
			"request": map[string]any{"namespace": namespace, "subResource": subResource, "operation": "UPDATE"}}
		for _, p := range programs {
			out, _, err := p.Eval(vars)
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if out.Value() != true {
				return false
			}
		}
		return true
	}
	for _, c := range []struct {
		name        string
		subResource string
		old, obj    map[string]any
		want        bool
	}{
		{"a new finalizer on the object", "", withFinalizers("a"), withFinalizers("a", "b"), true},
		{"a new finalizer through the status", "status", withFinalizers("a"), withFinalizers("a", "b"), true},
		{"the first finalizer", "status", withFinalizers(), withFinalizers("a"), true},
		{"a finalizer swapped for another", "", withFinalizers("a"), withFinalizers("b"), true},
		{"a finalizer held once more, the list as long", "status", withFinalizers("a", "b"), withFinalizers("a", "a"), true},
		{"a finalizer held once more", "", withFinalizers("a"), withFinalizers("a", "a"), true},
		{"a finalizer removed", "", withFinalizers("a", "b"), withFinalizers("a"), false},
		{"the finalizers reordered", "", withFinalizers("a", "b"), withFinalizers("b", "a"), false},
		{"nothing about finalizers", "status", withFinalizers("a"), withFinalizers("a"), false},
		{"a Scale, which has none", "scale", withFinalizers(), withFinalizers(), false},
	} {
		if got := sent("shop-production", c.subResource, c.old, c.obj); got != c.want {
			t.Errorf("%s: sent %t, want %t", c.name, got, c.want)
		}
	}
	for _, ns := range exempt {
		if sent(ns, "", withFinalizers(), withFinalizers("a")) {
			t.Errorf("an UPDATE that adds a finalizer in the exempt namespace %s is sent", ns)
		}
	}
}
