// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func weightedService(entries ...map[string]any) *unstructured.Unstructured {
	list := make([]any, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	u := desiredObject(gvkTraefikSvcTest, map[string]any{"weighted": map[string]any{"services": list}}).Object
	return u
}

func entry(name string, port, weight int64) map[string]any {
	return map[string]any{"name": name, "port": port, "weight": weight}
}

// Codex on #1074: the read back accepted any two weights adding up to 100 (0/100 where the
// last safe step was 80/20), and never checked ports, namespaces or duplicates.
func TestRecoveredWeightsAreTheBootstrapOrTheStepWeight(t *testing.T) {
	desired := weightedService(entry("web-stable", 80, 100), entry("web-canary", 80, 0))
	cases := []struct {
		name string
		back *unstructured.Unstructured
		ok   bool
	}{
		{"bootstrap 100/0", weightedService(entry("web-stable", 80, 100), entry("web-canary", 80, 0)), true},
		{"the step's 80/20", weightedService(entry("web-stable", 80, 80), entry("web-canary", 80, 20)), true},
		{"all traffic to the canary", weightedService(entry("web-stable", 80, 0), entry("web-canary", 80, 100)), false},
		{"another weight", weightedService(entry("web-stable", 80, 50), entry("web-canary", 80, 50)), false},
		{"weights not adding up", weightedService(entry("web-stable", 80, 90), entry("web-canary", 80, 20)), false},
		{"another port", weightedService(entry("web-stable", 8080, 100), entry("web-canary", 80, 0)), false},
		{"a duplicate", weightedService(entry("web-stable", 80, 50), entry("web-stable", 80, 50)), false},
		{"another service", weightedService(entry("web-stable", 80, 100), entry("web-other", 80, 0)), false},
		{"one service only", weightedService(entry("web-stable", 80, 100)), false},
		{"another namespace", weightedService(map[string]any{"name": "web-stable", "port": int64(80), "weight": int64(100), "namespace": "other"}, entry("web-canary", 80, 0)), false},
	}
	for _, c := range cases {
		_, err := checkWeights(desired, c.back, "web-stable", "web-canary", 20)
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && !errors.Is(err, ErrRecoveryMismatch) {
			t.Errorf("%s: err = %v, want ErrRecoveryMismatch", c.name, err)
		}
	}
}

// Codex on #1074: the recovery took its target step from the Rollout's status after the loss,
// and a crash of Argo Rollouts between its weight write and its status update leaves the two
// apart. Only a distribution read consistent (the weights of the Rollout's current step on
// the recorded ReplicaSets) is recorded as safe; a torn one leaves the previous record.
func TestOnlyAConsistentDistributionIsRecordedAsSafe(t *testing.T) {
	ctx := context.Background()
	gvkRollout := schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Rollout"}
	rollout := child{gvk: gvkRollout, name: "web", uid: "u-rollout", labelled: true, revision: "1"}.object()
	rollout.Object["spec"] = map[string]any{"strategy": map[string]any{"canary": map[string]any{"steps": []any{
		map[string]any{"setWeight": int64(20)}, map[string]any{"pause": map[string]any{}},
		map[string]any{"setWeight": int64(50)}, map[string]any{"pause": map[string]any{}},
	}}}}
	rollout.Object["status"] = map[string]any{"stableRS": "h1", "currentPodHash": "h2", "currentStepIndex": int64(1)}
	ts := child{gvk: gvkTraefikSvcTest, name: "web", uid: "u-ts", labelled: true, revision: "1"}.object()
	ts.Object["spec"] = map[string]any{"weighted": map[string]any{"services": []any{entry("web-stable", 80, 80), entry("web-canary", 80, 20)}}}
	stable := child{gvk: gvkServiceTest, name: "web-stable", uid: "u-stable", labelled: true, revision: "1"}.object()
	canary := child{gvk: gvkServiceTest, name: "web-canary", uid: "u-canary", labelled: true, revision: "1"}.object()
	a, c := pruneFixture(t, nil, []*Record{
		record(gvkRollout, "rollouts", "web", "u-rollout", 1), record(gvkTraefikSvcTest, "traefikservices", "web", "u-ts", 1),
		record(gvkServiceTest, "services", "web-stable", "u-stable", 1), record(gvkServiceTest, "services", "web-canary", "u-canary", 1),
	})
	for _, u := range []*unstructured.Unstructured{rollout, ts, stable, canary} {
		if err := c.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	w := WeightedRoute{
		Rollout:       RefOf(rollout),
		Weighted:      Desired{Object: weightedService(entry("web-stable", 80, 100), entry("web-canary", 80, 0))},
		StableService: "web-stable", CanaryService: "web-canary",
	}
	w.Weighted.Object.SetNamespace("env")
	w.Weighted.Object.SetName("web")
	safe := func() SafeDistribution {
		raw, ok, err := a.Journal.Value(ctx, safeKey(RefOf(ts)))
		if err != nil || !ok {
			t.Fatalf("no safe distribution recorded (%v)", err)
		}
		var d SafeDistribution
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	if ok, err := a.ObserveWeights(ctx, w); err != nil || !ok {
		t.Fatalf("80/20 at step 1: consistent=%v err=%v", ok, err)
	}
	if d := safe(); d.Weights["web-canary"] != 20 || d.StableHash != "h1" || d.CanaryHash != "h2" || d.StepIndex != 1 {
		t.Fatalf("recorded %+v", d)
	}

	// Argo Rollouts wrote the next step's weight and died before its status update.
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvkTraefikSvcTest)
	if err := c.Get(ctx, client.ObjectKeyFromObject(ts), live); err != nil {
		t.Fatal(err)
	}
	live.Object["spec"] = map[string]any{"weighted": map[string]any{"services": []any{entry("web-stable", 80, 50), entry("web-canary", 80, 50)}}}
	if err := c.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.ObserveWeights(ctx, w); err != nil || ok {
		t.Fatalf("50/50 at step 1: consistent=%v err=%v, want inconsistent", ok, err)
	}
	if d := safe(); d.Weights["web-canary"] != 20 {
		t.Errorf("a torn distribution replaced the safe one: %+v", d)
	}
	// The weighted service at 100/0 while the Rollout is at a 20% step is not consistent either.
	if err := c.Get(ctx, client.ObjectKeyFromObject(ts), live); err != nil {
		t.Fatal(err)
	}
	live.Object["spec"] = map[string]any{"weighted": map[string]any{"services": []any{entry("web-stable", 80, 100), entry("web-canary", 80, 0)}}}
	if err := c.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.ObserveWeights(ctx, w); err != nil || ok {
		t.Fatalf("100/0 at step 1: consistent=%v err=%v, want inconsistent", ok, err)
	}
	if d := safe(); d.Weights["web-canary"] != 20 {
		t.Errorf("a distribution off the step replaced the safe one: %+v", d)
	}
}
