// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getloopscale/loop-runtime/operators/internal/apply"
)

// Traefik's weighted round robin is deterministic, so a window of 1000 answers lands within
// a few answers of the weight. Five points leave room for the requests in flight when the
// window opens.
const shareTolerance = 0.05

// reconcile applies the same release reconciles times, as forced reconciles of the operator
// would, and returns the writes they sent.
func reconcile(t *testing.T, e *env, revision int64, desired []apply.Desired, reconciles int) int {
	t.Helper()
	writes := 0
	for i := 0; i < reconciles; i++ {
		e.restart(revision, 0, false)
		if err := e.applyAll(context.Background(), desired); err != nil {
			t.Fatalf("reconcile %d: %v", i+1, err)
		}
		writes += e.writer.Writes()
		if e.writer.Writes() > 0 {
			t.Logf("reconcile %d wrote %v", i+1, e.writer.Written())
			for _, d := range desired {
				live := get(t, e.raw, d.Object.GroupVersionKind(), e.ns, d.Object.GetName())
				var managers []string
				for _, m := range live.GetManagedFields() {
					managers = append(managers, m.Manager+":"+string(m.Operation))
				}
				t.Logf("  %s/%s managers %v", d.Object.GetKind(), d.Object.GetName(), managers)
			}
		}
	}
	return writes
}

// checkStep checks, at a paused canary step, the weights, the selectors Argo Rollouts owns and
// the traffic measured through Traefik.
func checkStep(t *testing.T, e *env, tr *traffic, canaryWeight int64, canaryText string) window {
	t.Helper()
	got := weights(t, e.raw, e.ns)
	if got["web-stable"] != 100-canaryWeight || got["web-canary"] != canaryWeight {
		t.Errorf("weights %v, want stable %d and canary %d", got, 100-canaryWeight, canaryWeight)
	}
	_, _, stableRS, currentHash := rolloutPhase(t, e.raw, e.ns)
	for svc, want := range map[string]string{"web-stable": stableRS, "web-canary": currentHash} {
		sel, _, _ := unstructured.NestedStringMap(get(t, e.raw, gvkService, e.ns, svc).Object, "spec", "selector")
		if sel["rollouts-pod-template-hash"] != want {
			t.Errorf("%s selects template hash %q, want %q (selector %v)", svc, sel["rollouts-pod-template-hash"], want, sel)
		}
	}
	w := tr.measure(t, 1000)
	share := w.share(canaryText)
	if w.failures != 0 {
		t.Errorf("%d requests failed at canary weight %d; first: %s", w.failures, canaryWeight, w.first)
	}
	if math.Abs(share-float64(canaryWeight)/100) > shareTolerance {
		t.Errorf("canary share %.3f over %d answers, want %.2f within %.2f (%v)", share, w.total(),
			float64(canaryWeight)/100, shareTolerance, w.answers)
	}
	t.Logf("weight %d: %d answers, canary share %.3f, failures %d", canaryWeight, w.total(), share, w.failures)
	return w
}

// TestCanaryKeepsWeightsThroughReconciles: forced reconciles at every canary step change
// neither the weights Argo Rollouts set nor the template hash it put in the Service selectors,
// and the traffic measured through Traefik follows the steps (plan section 6.2).
func TestCanaryKeepsWeightsThroughReconciles(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "canary-weights")
	s := server{ns: e.ns, text: "v1", replicas: 4}
	if err := e.applyAll(ctx, s.desired()); err != nil {
		t.Fatal(err)
	}
	waitHealthy(t, e.raw, e.ns)
	tr := startTraffic(t, host(e.ns))
	waitServing(t, tr, "v1")

	s.text = "v2"
	e.restart(2, 0, false)
	if err := e.applyAll(ctx, s.desired()); err != nil {
		t.Fatal(err)
	}
	base, _ := tr.failuresSince()
	for _, step := range []struct {
		index  int64
		weight int64
	}{{1, 20}, {3, 50}} {
		waitStep(t, e.raw, e.ns, step.index)
		if w := reconcile(t, e, 2, s.desired(), 5); w != 0 {
			t.Errorf("five reconciles at weight %d sent %d writes, want 0", step.weight, w)
		}
		checkStep(t, e, tr, step.weight, "v2")
		promote(t, e.raw, e.ns)
	}
	waitHealthy(t, e.raw, e.ns)
	// Traefik follows the stable Service's new selector a moment after the Rollout reports
	// Healthy; the old pods keep answering, so the switch costs no request.
	healthy := time.Now()
	waitServing(t, tr, "v2")
	t.Logf("only v2 answers %s after the Rollout reported Healthy", time.Since(healthy).Round(time.Millisecond))
	w := tr.measure(t, 500)
	if w.share("v2") != 1 {
		t.Errorf("after the promotion the answers are %v, want only v2", w.answers)
	}
	if all, first := tr.failuresSince(); all != base {
		t.Errorf("%d requests failed from the v2 release through the promotion; first: %s", all-base, first)
	}
}

// cronWindow returns a KEDA cron trigger active from a minute ago for half an hour.
func cronWindow(desired int) map[string]any {
	now := time.Now().UTC()
	start := now.Add(-time.Minute).Minute()
	end := now.Add(30 * time.Minute).Minute()
	return map[string]any{
		"type": "cron",
		"metadata": map[string]any{
			"timezone":        "Etc/UTC",
			"start":           fmt.Sprintf("%d * * * *", start),
			"end":             fmt.Sprintf("%d * * * *", end),
			"desiredReplicas": fmt.Sprint(desired),
		},
	}
}

func scaledObject(ns string, trigger map[string]any) apply.Desired {
	return apply.Desired{Object: object(gvkScaledObject, ns, "web", map[string]any{
		"scaleTargetRef":  map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout", "name": "web"},
		"minReplicaCount": int64(2),
		"maxReplicaCount": int64(8),
		"pollingInterval": int64(5),
		"triggers":        []any{trigger},
	})}
}

func rolloutReplicas(t *testing.T, e *env) int64 {
	t.Helper()
	n, _, _ := unstructured.NestedInt64(get(t, e.raw, gvkRollout, e.ns, "web").Object, "spec", "replicas")
	return n
}

// TestHPAScalesDuringServerCanary: the HPA KEDA drives scales a server in the middle of its
// canary. The operator keeps the weights and selectors of Argo Rollouts, the Rollout keeps
// the count the HPA wrote, and the traffic follows the step (plan section 8, R5).
func TestHPAScalesDuringServerCanary(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "canary-hpa")
	s := server{ns: e.ns, text: "v1"}
	desired := append(s.desired(), scaledObject(e.ns, cronWindow(4)))
	if err := e.applyAll(ctx, desired); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Minute, "KEDA to scale the Rollout to 4", func() (bool, error) {
		return rolloutReplicas(t, e) == 4, nil
	})
	waitHealthy(t, e.raw, e.ns)
	tr := startTraffic(t, host(e.ns))
	waitServing(t, tr, "v1")

	s.text = "v2"
	desired = append(s.desired(), scaledObject(e.ns, cronWindow(4)))
	e.restart(2, 0, false)
	if err := e.applyAll(ctx, desired); err != nil {
		t.Fatal(err)
	}
	waitStep(t, e.raw, e.ns, 1)

	// The HPA scales the server mid-canary: the release raises the count the trigger asks for.
	desired = append(s.desired(), scaledObject(e.ns, cronWindow(6)))
	e.restart(3, 0, false)
	if err := e.applyAll(ctx, desired); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Minute, "the HPA to scale the Rollout to 6", func() (bool, error) {
		return rolloutReplicas(t, e) == 6, nil
	})
	if w := reconcile(t, e, 3, desired, 5); w != 0 {
		t.Errorf("five reconciles after the HPA scaled sent %d writes, want 0", w)
	}
	if n := rolloutReplicas(t, e); n != 6 {
		t.Errorf("the reconciles moved the Rollout from the 6 replicas the HPA wrote to %d", n)
	}
	checkStep(t, e, tr, 20, "v2")
}

// TestCanaryRecoversFromMissingWeightedService: the TraefikService disappears in the middle
// of a canary. The operator stops the Rollout, sends the route to the preserved stable path,
// checks its endpoints, recreates the weighted service at 100/0, restores the route and lets
// the Rollout resume its step, which the traffic then follows (plan section 6.2, B7).
func TestCanaryRecoversFromMissingWeightedService(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "canary-recover")
	s := server{ns: e.ns, text: "v1", replicas: 2}
	if err := e.applyAll(ctx, s.desired()); err != nil {
		t.Fatal(err)
	}
	waitHealthy(t, e.raw, e.ns)
	tr := startTraffic(t, host(e.ns))
	waitServing(t, tr, "v1")
	s.text = "v2"
	e.restart(2, 0, false)
	if err := e.applyAll(ctx, s.desired()); err != nil {
		t.Fatal(err)
	}
	waitStep(t, e.raw, e.ns, 1)
	checkStep(t, e, tr, 20, "v2")

	if err := e.raw.Delete(ctx, object(gvkTraefikService, e.ns, "web", nil)); err != nil {
		t.Fatal(err)
	}
	lost := time.Now()
	e.restart(2, 0, false)
	steps, err := e.applier.RecoverWeightedService(ctx, apply.WeightedRoute{
		Rollout:       apply.ObjectRef{GVK: gvkRollout, Namespace: e.ns, Name: "web"},
		Weighted:      s.weighted(),
		Route:         s.weightedRoute(),
		Fallback:      s.fallbackRoute(),
		StableService: "web-stable",
	})
	if err != nil {
		t.Fatalf("recovery: %v (steps %v)", err, steps)
	}
	want := []apply.RecoveryStep{apply.StepPaused, apply.StepFallbackRoute, apply.StepStableVerified,
		apply.StepRecreated, apply.StepWeightsRead, apply.StepRouteRestored, apply.StepResumed}
	if fmt.Sprint(steps) != fmt.Sprint(want) {
		t.Fatalf("recovery steps %v, want %v", steps, want)
	}
	t.Logf("the TraefikService was missing for %s until the route was restored", time.Since(lost).Round(time.Millisecond))

	// Deleting the TraefikService took the route down; the outage lasts until Traefik loads
	// the restored route.
	outage := time.Since(lost) + waitAnswering(t, tr)
	t.Logf("requests failed for %s after the TraefikService was deleted", outage.Round(time.Millisecond))
	if outage > 30*time.Second {
		t.Errorf("the route was down for %s after the recovery started, want under 30s", outage)
	}
	waitFor(t, 3*time.Minute, "Argo Rollouts to set the step weight again", func() (bool, error) {
		got := weights(t, e.raw, e.ns)
		return got["web-canary"] == 20, fmt.Errorf("weights %v", got)
	})
	if paused, _, _ := unstructured.NestedBool(get(t, e.raw, gvkRollout, e.ns, "web").Object, "spec", "paused"); paused {
		t.Error("the Rollout is still paused after the recovery")
	}
	checkStep(t, e, tr, 20, "v2")
	route := get(t, e.raw, gvkIngressRoute, e.ns, "web")
	routes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	if fmt.Sprint(routes) == "" || !containsTraefikService(routes) {
		t.Errorf("the route does not point at the TraefikService again: %v", routes)
	}
}

func containsTraefikService(routes []any) bool {
	for _, r := range routes {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		svcs, _ := m["services"].([]any)
		for _, s := range svcs {
			if sm, ok := s.(map[string]any); ok && sm["kind"] == "TraefikService" && sm["name"] == "web" {
				return true
			}
		}
	}
	return false
}
