// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

	// The failure counter runs from before the release to after the promotion: reconciles,
	// steps and measurements included.
	base, _ := tr.failuresSince()
	s.text = "v2"
	e.restart(2, 0, false)
	if err := e.applyAll(ctx, s.desired()); err != nil {
		t.Fatal(err)
	}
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
	base, _ := tr.failuresSince()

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
	if all, first := tr.failuresSince(); all != base {
		t.Errorf("%d requests failed from the v2 release through the scaling; first: %s", all-base, first)
	}
}

func (s server) weightedRoutes(probe func(context.Context) error) apply.WeightedRoute {
	return apply.WeightedRoute{
		Rollout:       apply.ObjectRef{GVK: gvkRollout, Namespace: s.ns, Name: "web"},
		Weighted:      s.weighted(),
		Route:         s.weightedRoute(),
		Fallback:      s.fallbackRoute(),
		StableService: "web-stable",
		CanaryService: "web-canary",
		Probe:         probe,
	}
}

// routeProbe proves the restored route serves: 50 requests in a row answered, through
// Traefik, within a minute.
func routeProbe(t *testing.T, tr *traffic) func(context.Context) error {
	return func(ctx context.Context) error {
		deadline := time.Now().Add(time.Minute)
		for time.Now().Before(deadline) {
			if w := tr.measure(t, 50); w.failures == 0 {
				return nil
			}
		}
		return fmt.Errorf("the route did not answer 50 requests in a row within a minute")
	}
}

// TestCanaryRecoversFromMissingWeightedService: the TraefikService disappears in the middle
// of a canary at 20%. The operator pauses the Rollout, sends the route to the preserved
// stable path, verifies its endpoints, recreates the weighted service at 100/0, reads it
// back, restores the route, proves traffic through it and resumes the Rollout (plan section
// 6.2, B7). The recovery is then repeated with the operator dying after each of its writes,
// the journal's included, with the answer lost: a new process resumes from the journal, even
// once the TraefikService exists again. Each time, from the first request the route answers
// after the loss, no request fails, and the canary is back at 20% of measured traffic.
func TestCanaryRecoversFromMissingWeightedService(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "canary-recover")
	recoveryKey := "recovery." + e.ns + ".web"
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

	recoverOnce := func(label string, failAt int) (int, string) {
		t.Helper()
		if err := e.raw.Delete(ctx, object(gvkTraefikService, e.ns, "web", nil)); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		lost := time.Now()
		e.restart(2, failAt, true)
		steps, err := e.applier.RecoverWeightedService(ctx, s.weightedRoutes(routeProbe(t, tr)))
		injected, _ := e.writer.Injected()
		writes := e.writer.Writes()
		if failAt > 0 {
			if injected == "" {
				return writes, ""
			}
			if !errors.Is(err, errCrash) {
				t.Fatalf("%s at %s: err = %v (steps %v), want the injected crash", label, injected, err, steps)
			}
			e.restart(2, 0, false)
			more, err := e.applier.RecoverWeightedService(ctx, s.weightedRoutes(routeProbe(t, tr)))
			if err != nil {
				t.Fatalf("%s at %s: the next process did not finish the recovery: %v (steps %v)", label, injected, err, more)
			}
			// A process that died on the journal write clearing the finished recovery leaves
			// nothing to resume: the next one must find no state and do nothing.
			_, pending, jerr := e.applier.Journal.Value(ctx, recoveryKey)
			if jerr != nil {
				t.Fatal(jerr)
			}
			finished := len(more) == 0 && !pending
			if !finished && (len(more) == 0 || more[len(more)-1] != apply.StepResumed) {
				t.Fatalf("%s at %s: the next process ran %v, want the steps up to %s", label, injected, more, apply.StepResumed)
			}
			// A CREATE whose Begin was stored and whose request was never sent (the process
			// died on the journal write) has no evidence and stays open, as it must (plan
			// section 4.3); anything else must have closed.
			for _, o := range e.drain(t) {
				if o.Kind != apply.OpCreate || !strings.HasPrefix(injected, "update ConfigMap/journal-") {
					t.Fatalf("%s at %s: operation left open: %s", label, injected, o)
				}
				t.Logf("%s at %s: open, as it must stay: %s", label, injected, o)
				if err := e.applier.Journal.Complete(ctx, o.ID, nil); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			want := []apply.RecoveryStep{apply.StepPaused, apply.StepFallbackRoute, apply.StepStableVerified,
				apply.StepRecreated, apply.StepWeightsVerified, apply.StepRouteRestored, apply.StepTrafficVerified, apply.StepResumed}
			if err != nil || fmt.Sprint(steps) != fmt.Sprint(want) {
				t.Fatalf("%s: steps %v err %v, want %v", label, steps, err, want)
			}
		}
		// Traefik answers 404 from the moment it drops the missing TraefikService until it
		// loads the fallback route. That outage is one window: from the first request
		// answered after it, none may fail.
		failed, firstFailure, outage, back := 0, "", time.Time{}, time.Time{}
		for _, ev := range tr.since(lost) {
			switch {
			case !ev.ok && outage.IsZero():
				outage = ev.at
			case ev.ok && !outage.IsZero() && back.IsZero():
				back = ev.at
			case !ev.ok && !back.IsZero():
				failed++
				if firstFailure == "" {
					firstFailure = ev.at.UTC().Format(time.RFC3339Nano) + " " + ev.detail
				}
			}
		}
		if !outage.IsZero() && back.IsZero() {
			t.Fatalf("%s: the route never answered again after the loss", label)
		}
		if failed != 0 {
			t.Errorf("%s at %s: %d requests failed after the route answered again; first: %s", label, injected, failed, firstFailure)
		}
		if outage.IsZero() {
			t.Logf("%s at %s: no request failed", label, injected)
		} else {
			t.Logf("%s at %s: route down for %s, then no failure", label, injected, back.Sub(outage).Round(time.Millisecond))
		}
		waitFor(t, 3*time.Minute, "Argo Rollouts to set the step weight again", func() (bool, error) {
			got := weights(t, e.raw, e.ns)
			return got["web-canary"] == 20, fmt.Errorf("weights %v", got)
		})
		if paused, _, _ := unstructured.NestedBool(get(t, e.raw, gvkRollout, e.ns, "web").Object, "spec", "paused"); paused {
			t.Errorf("%s: the Rollout is still paused after the recovery", label)
		}
		routes, _, _ := unstructured.NestedSlice(get(t, e.raw, gvkIngressRoute, e.ns, "web").Object, "spec", "routes")
		if !containsTraefikService(routes) {
			t.Errorf("%s: the route does not point at the TraefikService again: %v", label, routes)
		}
		return writes, injected
	}

	writes, _ := recoverOnce("clean recovery", 0)
	checkStep(t, e, tr, 20, "v2")
	t.Logf("a clean recovery takes %d writes", writes)
	for at := 1; at <= writes; at++ {
		if _, injected := recoverOnce(fmt.Sprintf("operator dies after write %d", at), at); injected == "" {
			t.Logf("write %d: this recovery took fewer writes", at)
		}
	}
	checkStep(t, e, tr, 20, "v2")
	if open := e.drain(t); len(open) != 0 {
		t.Errorf("operations left open: %v", open)
	}
}

// TestFailureBeforePromotionKeepsTrafficOnStable: the candidate never becomes ready (its
// readiness probe checks a port it does not serve). It is scaled up at weight 0, the Rollout
// aborts when it does not progress, and the operator applies the stable release again. No
// request fails and no request reaches the candidate, from the release to the rollback
// (plan section 8).
func TestFailureBeforePromotionKeepsTrafficOnStable(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "canary-fails")
	steps := []any{
		map[string]any{"setCanaryScale": map[string]any{"replicas": int64(1)}},
		map[string]any{"setWeight": int64(0)},
		map[string]any{"pause": map[string]any{}},
		map[string]any{"setWeight": int64(50)},
		map[string]any{"pause": map[string]any{}},
	}
	s := server{ns: e.ns, text: "v1", replicas: 2, steps: steps, progressDeadline: 30}
	if err := e.applyAll(ctx, s.desired()); err != nil {
		t.Fatal(err)
	}
	waitHealthy(t, e.raw, e.ns)
	tr := startTraffic(t, host(e.ns))
	waitServing(t, tr, "v1")
	start := time.Now()

	bad := s
	bad.text, bad.readyPort = "v2", echoPort+1
	e.restart(2, 0, false)
	if err := e.applyAll(ctx, bad.desired()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 4*time.Minute, "the Rollout to abort the candidate", func() (bool, error) {
		r := get(t, e.raw, gvkRollout, e.ns, "web")
		aborted, _, _ := unstructured.NestedBool(r.Object, "status", "abort")
		phase, _, _ := unstructured.NestedString(r.Object, "status", "phase")
		return aborted, fmt.Errorf("phase %s, abort %v", phase, aborted)
	})
	if got := weights(t, e.raw, e.ns); got["web-canary"] != 0 {
		t.Errorf("weights after the abort %v, want the canary at 0", got)
	}
	// The operator discards the candidate: the stable release, applied again.
	e.restart(3, 0, false)
	if err := e.applyAll(ctx, s.desired()); err != nil {
		t.Fatal(err)
	}
	waitHealthy(t, e.raw, e.ns)
	w := tr.measure(t, 500)
	failed, answers := 0, map[string]int{}
	first := ""
	for _, ev := range tr.since(start) {
		if !ev.ok {
			failed++
			if first == "" {
				first = ev.detail
			}
			continue
		}
		answers[ev.text]++
	}
	if failed != 0 {
		t.Errorf("%d requests failed from the bad release to the rollback; first: %s", failed, first)
	}
	if answers["v2"] != 0 || answers["v1"] == 0 {
		t.Errorf("answers %v from the bad release to the rollback, want only v1", answers)
	}
	t.Logf("from the bad release to the rollback: %v, failures %d (last window %v)", answers, failed, w.answers)
}

// TestPortChangeKeepsPreviousPathUntilVerified: the server moves to a new port, which needs
// a new workload and a new Service under their own names. First the new port fails (its pods
// never become ready): the change stops before the promotion, the route is never written and
// the previous path serves every request. Then the new port works: the route moves only after
// the new Service has ready endpoints and the decision is in the journal, and the old path
// is pruned only after the route serves the new one. No request fails in either attempt.
func TestPortChangeKeepsPreviousPathUntilVerified(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "port-change")
	path := func(name string, port, ready int64, text string) []apply.Desired {
		d := apply.Desired{Object: object(gvkDeployment, e.ns, name, map[string]any{
			"replicas": int64(2),
			"selector": map[string]any{"matchLabels": map[string]any{"app": name}},
			"template": podTemplate(name, text, port, ready),
		}), Modalities: manual}
		svc := apply.Desired{Object: object(gvkService, e.ns, name, map[string]any{
			"selector": map[string]any{"app": name},
			"ports":    []any{map[string]any{"name": "http", "port": int64(80), "targetPort": port, "protocol": "TCP"}},
		}), Modalities: direct}
		return []apply.Desired{d, svc}
	}
	routeTo := func(name string) apply.Desired {
		return route(e.ns, "web", map[string]any{"name": name, "port": int64(80)})
	}
	old := append(path("web-5678", echoPort, echoPort, "old"), routeTo("web-5678"))
	if err := e.applyAll(ctx, old); err != nil {
		t.Fatal(err)
	}
	tr := startTraffic(t, host(e.ns))
	waitServing(t, tr, "old")
	start := time.Now()
	routeRV := get(t, e.raw, gvkIngressRoute, e.ns, "web").GetResourceVersion()

	change := func(ready int64) apply.PathChange {
		next := path("web-5679", echoPort+1, ready, "new")
		return apply.PathChange{
			Key:      "web",
			Prepare:  next,
			Services: []string{"web-5679"},
			Route:    routeTo("web-5679"),
			Probe: func(ctx context.Context) error {
				deadline := time.Now().Add(time.Minute)
				for time.Now().Before(deadline) {
					if w := tr.measure(t, 50); w.failures == 0 && w.answers["new"] == w.total() {
						return nil
					}
				}
				return fmt.Errorf("the route did not serve only the new path within a minute")
			},
			Desired: append(next, routeTo("web-5679")),
			Kinds:   ownedKinds,
		}
	}

	// The new port fails: its readiness probe checks a port nothing serves.
	e.restart(2, 0, false)
	waitFor(t, 2*time.Minute, "the new pods to exist and stay unready", func() (bool, error) {
		err := e.applier.ChangePath(ctx, change(echoPort+2))
		var pre *apply.PreconditionError
		if errors.As(err, &pre) {
			// The Deployment controller wrote the new Deployment between its read and the
			// apply: the reconcile goes back to the queue.
			return false, err
		}
		if !errors.Is(err, apply.ErrPathNotReady) {
			t.Fatalf("a change to a port that never gets ready: err = %v, want ErrPathNotReady", err)
		}
		d := get(t, e.raw, gvkDeployment, e.ns, "web-5679")
		n, _, _ := unstructured.NestedInt64(d.Object, "status", "replicas")
		unavailable, _, _ := unstructured.NestedInt64(d.Object, "status", "unavailableReplicas")
		return n == 2 && unavailable == 2, fmt.Errorf("status replicas %d, unavailable %d", n, unavailable)
	})
	if rv := get(t, e.raw, gvkIngressRoute, e.ns, "web").GetResourceVersion(); rv != routeRV {
		t.Fatalf("the route was written (resourceVersion %s to %s) before the new path was ready", routeRV, rv)
	}
	if step, ok, err := e.applier.Journal.Value(ctx, "path.web"); err != nil || ok {
		t.Fatalf("the promotion was recorded (%q, %v) for a path that never got ready", step, err)
	}
	waitServing(t, tr, "old")

	// The new port works.
	e.restart(3, 0, false)
	waitFor(t, 3*time.Minute, "the path change to complete", func() (bool, error) {
		err := e.applier.ChangePath(ctx, change(echoPort+1))
		if err != nil && !errors.Is(err, apply.ErrPathNotReady) && !errors.Is(err, apply.ErrTerminating) {
			var pre *apply.PreconditionError
			if !errors.As(err, &pre) {
				t.Fatalf("path change: %v", err)
			}
		}
		return err == nil, err
	})
	waitFor(t, 2*time.Minute, "the old path to be gone", func() (bool, error) {
		err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "web-5678"}, object(gvkDeployment, e.ns, "web-5678", nil))
		return apierrors.IsNotFound(err), err
	})
	w := tr.measure(t, 500)
	if w.answers["new"] != w.total() {
		t.Errorf("after the change the answers are %v, want only the new path", w.answers)
	}
	failed, first := 0, ""
	for _, ev := range tr.since(start) {
		if !ev.ok {
			failed++
			if first == "" {
				first = ev.detail
			}
		}
	}
	if failed != 0 {
		t.Errorf("%d requests failed through the failed and the successful port change; first: %s", failed, first)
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
