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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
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

func (s server) weightedRoutes(probe func(context.Context, map[string]int64) error) apply.WeightedRoute {
	return apply.WeightedRoute{
		Rollout:       apply.ObjectRef{GVK: gvkRollout, Namespace: s.ns, Name: "web"},
		Weighted:      s.weighted(),
		StableRoute:   s.stableRoute(),
		StableService: "web-stable",
		CanaryService: "web-canary",
		Probe:         probe,
	}
}

// probeTolerance is how far the measured canary share of a window may be from a weight above
// zero read back: about four standard deviations at a 20% weight over 400 requests. A weight
// of zero tolerates no canary answer.
const probeTolerance = 0.08

// distributionProbe measures windows of 400 requests through the host until one matches the
// canary weight read back. Traefik applies a changed TraefikService some seconds after the
// API server stores it, so earlier windows may still show the distribution before; they
// are logged, and one minute without a matching window fails. Any failed request fails at
// once.
func distributionProbe(t *testing.T, tr *traffic, canaryText string) func(context.Context, map[string]int64) error {
	return func(ctx context.Context, weights map[string]int64) error {
		want := float64(weights["web-canary"]) / 100
		deadline := time.Now().Add(time.Minute)
		for {
			w := tr.measure(t, 400)
			if w.failures != 0 {
				return fmt.Errorf("%d requests failed; first: %s", w.failures, w.first)
			}
			share := w.share(canaryText)
			// A weight of 0 sends the canary nothing: one canary answer refutes it.
			if (want == 0 && w.answers[canaryText] == 0) || (want > 0 && math.Abs(share-want) <= probeTolerance) {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("canary share %.3f over %d answers a minute after the weights %v were read back", share, w.total(), weights)
			}
			t.Logf("canary share %.3f, the weights read back are %v: Traefik has not applied them yet", share, weights)
		}
	}
}

// observeSafe proves the distribution in force, traffic measured included, and records it as
// the last safe one, as the controller does on every reconcile of a canary.
func observeSafe(t *testing.T, e *env, s server, probe func(context.Context, map[string]int64) error) {
	t.Helper()
	waitFor(t, 3*time.Minute, "a distribution proven and recorded", func() (bool, error) {
		proven, why, err := e.applier.ObserveWeights(context.Background(), s.weightedRoutes(probe))
		if err != nil {
			return false, err
		}
		return proven, errors.New(why)
	})
}

// failuresFrom counts the requests that failed after t, and the first of them.
func failuresFrom(tr *traffic, t time.Time) (int, string) {
	failed, first := 0, ""
	for _, ev := range tr.since(t) {
		if !ev.ok {
			failed++
			if first == "" {
				first = ev.at.UTC().Format(time.RFC3339Nano) + " " + ev.detail
			}
		}
	}
	return failed, first
}

// TestCanaryRecoversFromMissingWeightedService: the TraefikService disappears in the middle
// of a canary at 20%. The stable route serves alone while it is gone, and the operator
// pauses the Rollout, verifies both endpoint sets against the last safe distribution,
// recreates the weighted service at 100/0, reads it back, measures traffic against it and
// resumes the Rollout (plan section 6.2, B7). The recovery is repeated with the operator dying
// after each of its writes, the journal's included, with the answer lost: a new process
// resumes from the journal. Then with the Rollout paused before the loss (the pause stays),
// and after a torn write of Argo Rollouts (a weight written without its step: the target
// stays the last safe one). From before each DELETE to the end of each recovery, no request
// may fail.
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
	probe := distributionProbe(t, tr, "v2")
	observeSafe(t, e, s, probe)
	// Operations whose Begin was stored and whose request was never sent: nothing may end them
	// on their own (plan section 4.3, neverSent), and nothing else may stay open.
	unsent := map[string]bool{}

	// finish calls the recovery again while it waits for a proven return, as the controller
	// does on its next reconciles.
	finish := func(label string, steps []apply.RecoveryStep, err error) ([]apply.RecoveryStep, error) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Minute)
		for errors.Is(err, apply.ErrAwaitingReturn) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: no proven return in four minutes: %v", label, err)
			}
			t.Logf("%s: %v", label, err)
			time.Sleep(2 * time.Second)
			var more []apply.RecoveryStep
			more, err = e.applier.RecoverWeightedService(ctx, s.weightedRoutes(probe))
			steps = append(steps, more...)
		}
		return steps, err
	}
	// recoverOnce deletes the weighted service and recovers it. With awaiting, the recovery
	// must stop open after resuming (nothing can prove the return yet), and the caller
	// finishes it.
	recoverOnce := func(label string, failAt int, awaiting bool) (int, string) {
		t.Helper()
		before := time.Now()
		if err := e.raw.Delete(ctx, object(gvkTraefikService, e.ns, "web", nil)); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		e.restart(2, failAt, true)
		steps, err := e.applier.RecoverWeightedService(ctx, s.weightedRoutes(probe))
		injected, sent := e.writer.Injected()
		writes := e.writer.Writes()
		switch {
		case awaiting:
			if !errors.Is(err, apply.ErrAwaitingReturn) || len(steps) == 0 || steps[len(steps)-1] != apply.StepResumed {
				t.Fatalf("%s: steps %v err %v, want resumed and awaiting a proven return", label, steps, err)
			}
			if _, open, jerr := e.applier.Journal.Value(ctx, recoveryKey); jerr != nil || !open {
				t.Fatalf("%s: the recovery was closed before a proven return (%v)", label, jerr)
			}
		case failAt > 0:
			if injected == "" {
				t.Fatalf("%s: the recovery took %d writes, fewer than %d (steps %v, err %v)", label, writes, failAt, steps, err)
			}
			if !errors.Is(err, errCrash) {
				t.Fatalf("%s at %s: err = %v (steps %v), want the injected crash", label, injected, err, steps)
			}
			e.restart(2, 0, false)
			more, err := e.applier.RecoverWeightedService(ctx, s.weightedRoutes(probe))
			more, err = finish(label, more, err)
			if err != nil {
				t.Fatalf("%s at %s: the next process did not finish the recovery: %v (steps %v)", label, injected, err, more)
			}
			// A process that died on the journal write closing the finished recovery leaves
			// nothing to resume: the next one must find no state and do nothing.
			_, pending, jerr := e.applier.Journal.Value(ctx, recoveryKey)
			if jerr != nil {
				t.Fatal(jerr)
			}
			finished := len(more) == 0 && !pending
			if !finished && (len(more) == 0 || more[len(more)-1] != apply.StepReturned) {
				t.Fatalf("%s at %s: the next process ran %v, want the steps up to %s", label, injected, more, apply.StepReturned)
			}
		default:
			steps, err = finish(label, steps, err)
			if err != nil || len(steps) == 0 || steps[len(steps)-1] != apply.StepReturned {
				t.Fatalf("%s: steps %v err %v, want the steps up to %s", label, steps, err, apply.StepReturned)
			}
		}
		for _, o := range e.drain(t) {
			if unsent[o.ID] {
				continue
			}
			if !neverSent(o, injected, sent) {
				t.Fatalf("%s at %s: operation left open: %s", label, injected, o)
			}
			unsent[o.ID] = true
			t.Logf("%s at %s: open, as it must stay: %s", label, injected, o)
		}
		if failed, first := failuresFrom(tr, before); failed != 0 {
			t.Errorf("%s at %s: %d requests failed from before the DELETE to the end of the recovery; first: %s", label, injected, failed, first)
		}
		routes, _, _ := unstructured.NestedSlice(get(t, e.raw, gvkIngressRoute, e.ns, "web").Object, "spec", "routes")
		if !containsTraefikService(routes) {
			t.Errorf("%s: the route does not point at the TraefikService: %v", label, routes)
		}
		return writes, injected
	}
	// backToStep proves the 20% step again, measured through the host, and checks no request
	// failed on the way.
	backToStep := func(label string, since time.Time) {
		t.Helper()
		waitFor(t, 3*time.Minute, label+": Argo Rollouts to set the step weight again", func() (bool, error) {
			got := weights(t, e.raw, e.ns)
			return got["web-canary"] == 20, fmt.Errorf("weights %v", got)
		})
		observeSafe(t, e, s, probe)
		if failed, first := failuresFrom(tr, since); failed != 0 {
			t.Errorf("%s: %d requests failed through the return to 20%%; first: %s", label, failed, first)
		}
	}
	pausedNow := func() bool {
		paused, _, _ := unstructured.NestedBool(get(t, e.raw, gvkRollout, e.ns, "web").Object, "spec", "paused")
		return paused
	}

	start := time.Now()
	writes, _ := recoverOnce("clean recovery", 0, false)
	recreate := ""
	for _, p := range e.writer.Points() {
		if strings.HasSuffix(p.name, " TraefikService/web") && !strings.HasPrefix(p.name, "journal") {
			recreate = p.name
			break
		}
	}
	backToStep("clean recovery", start)
	if recreate == "" {
		t.Fatal("the clean recovery wrote no TraefikService")
	}

	// While the weighted service is gone, the stable route serves alone. The recreation is
	// held until a window of requests is answered by the stable router only, all v1.
	if err := e.raw.Delete(ctx, object(gvkTraefikService, e.ns, "web", nil)); err != nil {
		t.Fatal(err)
	}
	e.restart(2, 0, false)
	held, release := e.writer.holdWrite(recreate)
	type outcome struct {
		steps []apply.RecoveryStep
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		steps, err := e.applier.RecoverWeightedService(ctx, s.weightedRoutes(probe))
		done <- outcome{steps, err}
	}()
	select {
	case <-held:
	case r := <-done:
		t.Fatalf("the recovery ended before recreating: %v %v", r.steps, r.err)
	case <-time.After(3 * time.Minute):
		t.Fatalf("the recovery did not reach %s in three minutes", recreate)
	}
	waitFor(t, 2*time.Minute, "a window served by the stable router alone", func() (bool, error) {
		w := tr.measure(t, 200)
		return w.failures == 0 && w.routes["stable"] == w.total() && w.answers["v1"] == w.total(), fmt.Errorf("%+v", w)
	})
	close(release)
	r := <-done
	if steps, err := finish("stable route alone", r.steps, r.err); err != nil || steps[len(steps)-1] != apply.StepReturned {
		t.Fatalf("stable route alone: steps %v err %v", steps, err)
	}
	backToStep("stable route alone", start)
	if pausedNow() {
		t.Error("the Rollout is still paused after the recovery")
	}
	t.Logf("a clean recovery takes %d writes", writes)
	for at := 1; at <= writes; at++ {
		label := fmt.Sprintf("operator dies after write %d", at)
		start := time.Now()
		recoverOnce(label, at, false)
		backToStep(label, start)
		if pausedNow() {
			t.Errorf("write %d: the Rollout is still paused after the recovery", at)
		}
	}

	// A pause that was there before the loss stays, and the recovery stays open while the
	// paused Rollout keeps the recreated service at 100/0.
	setPaused := func(paused bool) {
		t.Helper()
		r := get(t, e.raw, gvkRollout, e.ns, "web")
		patch := fmt.Sprintf(`{"spec":{"paused":%v}}`, paused)
		if err := e.raw.Patch(ctx, r, client.RawPatch(types.MergePatchType, []byte(patch)), client.FieldOwner("someone")); err != nil {
			t.Fatal(err)
		}
	}
	setPaused(true)
	start = time.Now()
	recoverOnce("recovery of a paused Rollout", 0, true)
	if !pausedNow() {
		t.Error("the recovery resumed a Rollout that was paused before the loss")
	}
	if got := weights(t, e.raw, e.ns); got["web-canary"] != 0 || got["web-stable"] != 100 {
		t.Errorf("the paused Rollout's weighted service reads %v, want 100/0", got)
	}
	if err := probe(ctx, map[string]int64{"web-stable": 100, "web-canary": 0}); err != nil {
		t.Errorf("paused after the recovery: %v", err)
	}
	setPaused(false)
	if steps, err := finish("recovery of a paused Rollout", nil, apply.ErrAwaitingReturn); err != nil || steps[len(steps)-1] != apply.StepReturned {
		t.Fatalf("recovery of a paused Rollout: steps %v err %v after the pause was lifted", steps, err)
	}
	backToStep("recovery of a paused Rollout", start)

	// A torn write of Argo Rollouts itself: promoted, it writes 50/50 on the weighted service,
	// and the status naming that step is refused, as a crash between the two writes would
	// leave it. The 50% step is recorded as desired and never as safe.
	barrier := startStatusBarrier(t, e.ns, 50)
	promote(t, e.raw, e.ns)
	waitFor(t, 3*time.Minute, "Argo Rollouts to write 50/50 on the weighted service", func() (bool, error) {
		got := weights(t, e.raw, e.ns)
		return got["web-canary"] == 50 && barrier.refused.Load() > 0, fmt.Errorf("weights %v, status writes refused %d", got, barrier.refused.Load())
	})
	rollout := get(t, e.raw, gvkRollout, e.ns, "web")
	if w, _, _ := unstructured.NestedInt64(rollout.Object, "status", "canary", "weights", "canary", "weight"); w == 50 {
		t.Fatalf("the Rollout's status names the canary at %d: the torn state was not held", w)
	}
	if proven, why, err := e.applier.ObserveWeights(ctx, s.weightedRoutes(probe)); err != nil || proven {
		t.Fatalf("the torn state was proven (%v, %s, %v)", proven, why, err)
	} else {
		t.Logf("torn state, not proven: %s", why)
	}
	if raw, _, err := e.applier.Journal.Value(ctx, "safe."+e.ns+".web"); err != nil || !strings.Contains(raw, `"web-canary":20`) {
		t.Fatalf("the safe distribution after a torn write is %s (%v), want the 20%% step", raw, err)
	}
	if raw, _, err := e.applier.Journal.Value(ctx, "desired."+e.ns+".web"); err != nil || !strings.Contains(raw, `"canaryWeight":50`) {
		t.Errorf("the desired step after a torn write is %s (%v), want the 50%% step", raw, err)
	}
	// The controller stops in the torn state and the weighted service is lost: the recovery
	// targets the 20% step, serves 100/0 and stays open until Argo Rollouts is back.
	scaleArgoRollouts(t, e.raw, 0)
	start = time.Now()
	recoverOnce("recovery after a torn write, controller down", 0, true)
	barrier.closed.Store(false)
	scaleArgoRollouts(t, e.raw, 1)
	steps, err := finish("recovery after a torn write", nil, apply.ErrAwaitingReturn)
	if err != nil || steps[len(steps)-1] != apply.StepReturned {
		t.Fatalf("recovery after a torn write: steps %v err %v", steps, err)
	}
	if failed, first := failuresFrom(tr, start); failed != 0 {
		t.Errorf("recovery after a torn write: %d requests failed; first: %s", failed, first)
	}
	waitStep(t, e.raw, e.ns, 3)
	checkStep(t, e, tr, 50, "v2")
	for _, o := range e.drain(t) {
		if !unsent[o.ID] {
			t.Errorf("operation left open: %s", o)
		}
	}
	t.Logf("operations never sent, left open: %d", len(unsent))
}

// scaleArgoRollouts sets the replicas of the Argo Rollouts controller and waits for that
// many ready pods. A test that stops it starts it again when it ends.
func scaleArgoRollouts(t *testing.T, c client.Client, replicas int32) {
	t.Helper()
	ctx := context.Background()
	list := &appsv1.DeploymentList{}
	if err := c.List(ctx, list, client.InNamespace("argo-rollouts")); err != nil || len(list.Items) != 1 {
		t.Fatalf("the Argo Rollouts controller: %d deployments, err %v", len(list.Items), err)
	}
	d := &list.Items[0]
	set := func(n int32) error {
		patch := fmt.Sprintf(`{"spec":{"replicas":%d}}`, n)
		return c.Patch(ctx, d, client.RawPatch(types.MergePatchType, []byte(patch)))
	}
	if err := set(replicas); err != nil {
		t.Fatal(err)
	}
	if replicas == 0 {
		t.Cleanup(func() { _ = set(1) })
	}
	waitFor(t, 3*time.Minute, fmt.Sprintf("%d Argo Rollouts pods", replicas), func() (bool, error) {
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods, client.InNamespace("argo-rollouts")); err != nil {
			return false, err
		}
		ready := 0
		for _, p := range pods.Items {
			for _, cond := range p.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue && p.DeletionTimestamp == nil {
					ready++
				}
			}
		}
		if replicas == 0 {
			return len(pods.Items) == 0, fmt.Errorf("%d pods left", len(pods.Items))
		}
		return ready == int(replicas), fmt.Errorf("%d ready", ready)
	})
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
		return withMarker(route(e.ns, "web", map[string]any{"name": name, "port": int64(80)}), "route-stable")
	}
	marker := routeMarker(e.ns, "route-stable", "stable")
	old := append(path("web-5678", echoPort, echoPort, "old"), marker, routeTo("web-5678"))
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
			Desired: append(next, marker, routeTo("web-5679")),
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
