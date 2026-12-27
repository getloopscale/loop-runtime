// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
	"github.com/getloopscale/loop-runtime/operators/internal/scaletozero"
)

// servingRouters plays every router of the cell: each serves the routes it is asked about.
type servingRouters struct{}

func (servingRouters) ServesService(context.Context, string, string, string, string) error {
	return nil
}

// routeOf is the Service the first route of the IngressRoute sends to.
func routeOf(t *testing.T, ns, name string) string {
	t.Helper()
	ingress := &unstructured.Unstructured{}
	ingress.SetAPIVersion("traefik.io/v1alpha1")
	ingress.SetKind("IngressRoute")
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, ingress); err != nil {
		t.Fatal(err)
	}
	routes, _, _ := unstructured.NestedSlice(ingress.Object, "spec", "routes")
	services, _ := routes[0].(map[string]any)["services"].([]any)
	name, _ = services[0].(map[string]any)["name"].(string)
	return name
}

// observeGeneration plays the Deployment controller, which envtest does not run: the API
// server counts a change of the annotations as a new generation of a Deployment, so the
// fence of CertifyFloor starts one, and the controller reports the same replicas for it.
func observeGeneration(t *testing.T, ns, name string) {
	t.Helper()
	ctx := context.Background()
	dep := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, dep); err != nil {
		t.Fatal(err)
	}
	if dep.Status.ObservedGeneration >= dep.Generation {
		return
	}
	dep.Status.ObservedGeneration = dep.Generation
	if err := admin.Status().Update(ctx, dep); err != nil {
		t.Fatal(err)
	}
}

// The exit of HTTP at zero fences the writes of /scale decided under minimum 0 before its
// route goes back to the Service (GFenceFresh, formal/delivery/ApplyDesign.tla): the
// autoscaler decided 2 for an app that runs 3, the guard admitted it under minimum 0, and it
// is still in flight when the minimum goes back to 3. Nothing else writes the Deployment
// here, so only the fence of CertifyFloor moves its resourceVersion: the write conflicts, and
// its retry meets the guard. Without the fence it would land after the route went back, and
// the app would serve with fewer replicas than its minimum.
func TestLeaveFencesAWriteOfScaleDecidedAtZero(t *testing.T) {
	ctx := context.Background()
	ns := environment(t, "leavefence")
	dep, _ := served(t, ns, "web", 3)
	trigger := map[string]any{"type": "external-push", "metadata": map[string]any{"scalerAddress": "keda-add-ons-http-external-scaler.keda:9090"}}
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(0), "maxReplicaCount": int64(3), "triggers": []any{trigger}})
	// The Deployment controller's report: the three replicas serve the current generation.
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	dep.Status.ObservedGeneration, dep.Status.Replicas, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas = dep.Generation, 3, 3, 3
	if err := admin.Status().Update(ctx, dep); err != nil {
		t.Fatal(err)
	}
	ingress := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": ns, "name": "web"},
		"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
			"kind": "Rule", "match": "Host(`web.example`)", "services": []any{map[string]any{"name": "interceptor", "port": int64(8080)}},
		}}},
	}}
	if err := admin.Create(ctx, ingress); err != nil {
		t.Fatal(err)
	}
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(scaletozero.InterceptorRouteGVK)
	route.SetName("web")
	app := scaletozero.App{Namespace: ns, Name: "web", IngressRoute: "web", EntryPoint: "websecure", Interceptor: "interceptor",
		InterceptorRoute: route, Trigger: trigger, Max: 3, Cooldown: 300}
	mode := scaletozero.Mode{Writer: writer(t, ns), Reader: admin, Chain: chain(t, ns), Routers: servingRouters{},
		Probe:   func(context.Context, scaletozero.App) error { return nil },
		Pending: func(context.Context, scaletozero.App) (int64, error) { return 0, nil }}

	release, done := heldLateWrite(t, dep, 2)
	to := scaletozero.Bounds{Min: 3, Max: 3, Triggers: []any{map[string]any{"type": "cpu", "metadata": map[string]any{"value": "70"}}}}
	deadline := time.Now().Add(15 * time.Second)
	var last error
	for routeOf(t, ns, "web") != "web" {
		if time.Now().After(deadline) {
			t.Fatalf("the route did not go back to the Service while the write was held; last step: %v", last)
		}
		_, last = mode.Leave(ctx, app, to)
		observeGeneration(t, ns, "web")
		if last != nil && !errors.Is(last, scaletozero.ErrNotYet) {
			var notYet *scalebounds.NotCertifiedError
			if !errors.As(last, &notYet) {
				t.Fatalf("a step of the way out: %v", last)
			}
		}
	}
	release()
	attempts := <-done
	if len(attempts) > 0 && attempts[0] == nil {
		t.Fatalf("a write of /scale decided at zero landed after the route went back: the app has %d replicas", replicasOf(t, ns, "web"))
	}
	if len(attempts) < 2 || !apierrors.IsConflict(attempts[0]) {
		t.Fatalf("the held write should conflict with the fence and be retried, got %v", attempts)
	}
	refusedByGuard(t, "the autoscaler's retry under the new minimum", attempts[len(attempts)-1])
	if n := replicasOf(t, ns, "web"); n != 3 {
		t.Fatalf("after the exit the app is scaled to %d, want 3", n)
	}
}
