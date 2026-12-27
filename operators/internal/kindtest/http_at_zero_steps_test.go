// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/scaletozero"
)

// holding serves every check of the real routers except those for the Service it holds.
type holding struct {
	routers scaletozero.Routers
	service string
}

func (h holding) ServesService(ctx context.Context, namespace, rule, entryPoint, service string) error {
	if service == h.service {
		return fmt.Errorf("the test holds every router off Service %s", service)
	}
	return h.routers.ServesService(ctx, namespace, rule, entryPoint, service)
}

var ingressRouteGVK = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRoute"}

// routedService is the Service the first route of the IngressRoute sends to.
func routedService(t *testing.T, ns, name string) string {
	t.Helper()
	ingress := &unstructured.Unstructured{}
	ingress.SetGroupVersionKind(ingressRouteGVK)
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, ingress); err != nil {
		t.Fatal(err)
	}
	routes, _, _ := unstructured.NestedSlice(ingress.Object, "spec", "routes")
	services, _ := routes[0].(map[string]any)["services"].([]any)
	if len(services) != 1 {
		t.Fatalf("IngressRoute %s/%s sends to %d services, want one", ns, name, len(services))
	}
	svc, _ := services[0].(map[string]any)["name"].(string)
	return svc
}

// hold takes steps more steps and runs check after each one: the step must not take the app
// past the condition the test holds false. The step's own errors are its waits.
func hold(t *testing.T, steps int, step func(context.Context) error, check func() error) {
	t.Helper()
	for i := 0; i < steps; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		_ = step(ctx)
		cancel()
		if err := check(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
	}
}

// availableOf is the number of available replicas of the Deployment, as its controller last
// reported them for its current generation; 0 while the report is older than the spec.
func availableOf(t *testing.T, ns, name string) int32 {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, dep); err != nil {
		t.Fatal(err)
	}
	if dep.Status.ObservedGeneration < dep.Generation {
		return 0
	}
	return dep.Status.AvailableReplicas
}

// holdPods creates a ResourceQuota that admits no more pods than the namespace runs now.
func holdPods(t *testing.T, ns string) *corev1.ResourceQuota {
	t.Helper()
	ctx := context.Background()
	pods := &corev1.PodList{}
	if err := admin.List(ctx, pods, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hold-pods"},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: *resource.NewQuantity(int64(len(pods.Items)), resource.DecimalSI)}},
	}
	if err := admin.Create(ctx, quota); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the quota counts the namespace's pods", time.Minute, func() bool {
		got := &corev1.ResourceQuota{}
		return admin.Get(ctx, client.ObjectKeyFromObject(quota), got) == nil && got.Status.Hard.Pods() != nil && !got.Status.Hard.Pods().IsZero()
	})
	return quota
}

// driveChecked is drive with check after every step.
func driveChecked(t *testing.T, what string, d time.Duration, step func(context.Context) (bool, error), check func() error) {
	t.Helper()
	drive(t, what, d, func(ctx context.Context) (bool, error) {
		done, err := step(ctx)
		if cerr := check(); cerr != nil {
			t.Fatal(cerr)
		}
		return done, err
	})
}

// Each step of HTTP at zero waits for the condition the model puts before it
// (formal/delivery/ApplyDesign.tla): the test holds one condition false at a time and takes
// more steps, which must not pass it. On the way in, the route waits for the interceptor to
// route the app (GRouteAfterTable) and minimum 0 waits for every router to serve the route
// (GMinAfterRoute). On the way out, the route stays on the interceptor until the minimum is
// written and certified, with the HTTP trigger kept while it is there (GWakeFirst,
// GFenceFresh), and the trigger and the InterceptorRoute stay until every router serves the
// Service and the interceptor holds no request of the app (GDropAfterRoute).
func TestHTTPAtZeroStepsWaitForTheirConditions(t *testing.T) {
	s := scaledEnvironment(t, "httpsteps")
	host := hostOf("httpsteps")
	app, _ := fixedServer(t, s, "web", host, 2)
	// KEDA leaves the app at its two replicas through the test: only the HPA moves them.
	app.Cooldown = 600
	eventually(t, "the app runs its two replicas", 2*time.Minute, func() bool {
		dep := &appsv1.Deployment{}
		return admin.Get(context.Background(), client.ObjectKey{Namespace: s.ns, Name: "web"}, dep) == nil && dep.Status.ReadyReplicas == 2
	})
	real := scaletozero.Mode{Writer: s.w, Reader: operatorAPI, Chain: s.chain(), Routers: operatorRouters(t), Probe: interceptorProbe, Pending: interceptorPending}

	noTable := real
	noTable.Probe = func(context.Context, scaletozero.App) error {
		return errors.New("the test holds the app out of the interceptor")
	}
	hold(t, 5, func(ctx context.Context) error { _, err := noTable.Enter(ctx, app); return err }, func() error {
		if svc := routedService(t, s.ns, "web"); svc != "web" {
			return fmt.Errorf("the route moved to %s before the interceptor routed the app", svc)
		}
		return nil
	})

	noRouters := real
	noRouters.Routers = holding{real.Routers, "interceptor"}
	enterHeld := func(ctx context.Context) error { _, err := noRouters.Enter(ctx, app); return err }
	drive(t, "move the route to the interceptor", 2*time.Minute, func(ctx context.Context) (bool, error) {
		err := enterHeld(ctx)
		return routedService(t, s.ns, "web") == "interceptor", err
	})
	hold(t, 5, enterHeld, func() error {
		if minReplicas, triggers := scaledObjectSpec(t, s.ns, "web"); minReplicas != 2 || contains(triggers, "external-push") {
			return fmt.Errorf("minimum %d with triggers %v was written before every router served the interceptor", minReplicas, triggers)
		}
		return nil
	})

	drive(t, "enter HTTP at zero", 2*time.Minute, func(ctx context.Context) (bool, error) { return real.Enter(ctx, app) })

	// Out to a count above the one the app runs, so the Deployment is below the new minimum
	// until the HPA scales it.
	to := scaletozero.Bounds{Min: 3, Max: 3, Triggers: s.scaledObject("web", 3).Object["spec"].(map[string]any)["triggers"].([]any)}
	onTheWayOut := func() error {
		minReplicas, triggers := scaledObjectSpec(t, s.ns, "web")
		switch routedService(t, s.ns, "web") {
		case "interceptor":
			if !contains(triggers, "external-push") {
				return fmt.Errorf("the route is on the interceptor and the ScaledObject has triggers %v, without the HTTP one", triggers)
			}
		case "web":
			if n := availableOf(t, s.ns, "web"); int64(n) < to.Min {
				return fmt.Errorf("the route went back to the Service with %d replicas available and minimum %d, want at least %d", n, minReplicas, to.Min)
			}
		}
		return nil
	}

	noService := real
	noService.Routers = holding{real.Routers, "web"}
	leaveHeld := func(ctx context.Context) error { _, err := noService.Leave(ctx, app, to); return err }

	// The hold points keep the next write of /scale by KEDA's operator, which scales the
	// Deployment up to a new minimum, and by the HPA, so the Deployment stays below it: the
	// floor cannot be certified, and the route must stay on the interceptor.
	kedaHeld, kedaRelease := kedaScaleHolds.arm(s.ns)
	t.Cleanup(kedaRelease)
	hpaHeld, hpaRelease := scaleHolds.arm(s.ns)
	t.Cleanup(hpaRelease)
	release := func() { kedaRelease(); hpaRelease() }
	if err := leaveHeld(context.Background()); err != nil && !errors.Is(err, scaletozero.ErrNotYet) {
		t.Logf("the first step of the way out: %v", err)
	}
	if minReplicas, _ := scaledObjectSpec(t, s.ns, "web"); minReplicas != to.Min {
		t.Fatalf("the first step of the way out wrote minimum %d, want %d", minReplicas, to.Min)
	}
	select {
	case <-kedaHeld:
	case <-hpaHeld:
	case <-time.After(2 * time.Minute):
		t.Fatal("neither KEDA nor the HPA wrote /scale after the new minimum")
	}
	heldAt := time.Now()
	hold(t, 5, leaveHeld, func() error {
		if err := onTheWayOut(); err != nil {
			return err
		}
		if svc := routedService(t, s.ns, "web"); svc != "interceptor" {
			return fmt.Errorf("the route went back to %s while the write of /scale was held", svc)
		}
		return nil
	})
	// The API server waits 30 seconds for the hold point: past that, the write fails on the
	// webhook's timeout and the hold proved nothing.
	if waited := time.Since(heldAt); waited > 25*time.Second {
		t.Fatalf("the write of /scale was held for %s, past what the API server waits for", waited)
	}
	// A ResourceQuota of the pods the app runs keeps the Deployment's new replica from being
	// created once KEDA and the HPA write the minimum: the floor is certified, and the route
	// must still wait for the replicas to be available.
	quota := holdPods(t, s.ns)
	release()
	eventually(t, "the HPA scales the Deployment to the new minimum", 2*time.Minute, func() bool { return int64(replicasOf(t, s.ns, "web")) >= to.Min })
	hold(t, 5, leaveHeld, func() error {
		if err := onTheWayOut(); err != nil {
			return err
		}
		if svc := routedService(t, s.ns, "web"); svc != "interceptor" {
			return fmt.Errorf("the route went back to %s with %d replicas available", svc, availableOf(t, s.ns, "web"))
		}
		return nil
	})
	if err := admin.Delete(context.Background(), quota); err != nil {
		t.Fatal(err)
	}
	driveChecked(t, "move the route back to the Service", 2*time.Minute, func(ctx context.Context) (bool, error) {
		err := leaveHeld(ctx)
		return routedService(t, s.ns, "web") == "web", err
	}, onTheWayOut)
	hold(t, 5, leaveHeld, func() error {
		if _, triggers := scaledObjectSpec(t, s.ns, "web"); !contains(triggers, "external-push") || !interceptorRouteExists(t, s.ns, "web") {
			return fmt.Errorf("the HTTP trigger (triggers %v) or the InterceptorRoute went before every router served the Service", triggers)
		}
		return nil
	})

	busy := real
	busy.Pending = func(context.Context, scaletozero.App) (int64, error) { return 1, nil }
	hold(t, 5, func(ctx context.Context) error { _, err := busy.Leave(ctx, app, to); return err }, func() error {
		if !interceptorRouteExists(t, s.ns, "web") {
			return errors.New("the InterceptorRoute was removed while the interceptor held a request of the app")
		}
		return nil
	})

	driveChecked(t, "leave HTTP at zero", 2*time.Minute, func(ctx context.Context) (bool, error) { return real.Leave(ctx, app, to) }, onTheWayOut)
	if minReplicas, triggers := scaledObjectSpec(t, s.ns, "web"); minReplicas != 3 || contains(triggers, "external-push") || interceptorRouteExists(t, s.ns, "web") {
		t.Fatalf("out of HTTP at zero the ScaledObject has minimum %d and triggers %v, InterceptorRoute present %v", minReplicas, triggers, interceptorRouteExists(t, s.ns, "web"))
	}
}
