// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
	"github.com/getloopscale/loop-runtime/operators/internal/scaletozero"
)

// The add-on's interceptor, as install.sh installs it.
const (
	interceptorNamespace = "keda"
	interceptorSelector  = "app.kubernetes.io/component=interceptor"
	interceptorProxyPort = "8080"
)

// fixedServer is a server at a fixed count through its canonical ScaledObject, routed to its
// own Service by an IngressRoute that already carries the route header Middleware, with the
// interceptor's Service of the namespace beside it: what the renderer emits for a server that
// may scale to zero, before it does.
func fixedServer(t *testing.T, s *scaled, app, host string, replicas int64) (scaletozero.App, scaletozero.Bounds) {
	t.Helper()
	ctx := context.Background()
	if err := admin.Create(ctx, backendDeployment(t, s.ns, app, int32(replicas))); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.ns, Name: app},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": app},
			Ports: []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080)}}},
	}
	if err := admin.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	objects := scaleToZeroObjects(s.ns, app, host)
	route, zeroSO, header, interceptor, ingress := objects[0], objects[1], objects[2], objects[3], objects[4]
	trigger := zeroSO.Object["spec"].(map[string]any)["triggers"].([]any)[0].(map[string]any)

	so := s.scaledObject(app, replicas)
	spec := so.Object["spec"].(map[string]any)
	spec["maxReplicaCount"] = replicas
	fixed := scaletozero.Bounds{Min: replicas, Max: replicas, Triggers: spec["triggers"].([]any)}
	if err := admin.Create(ctx, so); err != nil {
		t.Fatalf("create the ScaledObject: %v", err)
	}
	// The route leads to the app's own Service.
	for _, r := range ingress.Object["spec"].(map[string]any)["routes"].([]any) {
		r.(map[string]any)["services"] = []any{map[string]any{"name": app, "port": int64(8080)}}
	}
	// The interceptor's Service is one per namespace, as the renderer emits it once per
	// environment: the namespace's second server finds it there.
	if err := admin.Create(ctx, interceptor); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the interceptor's Service: %v", err)
	}
	for _, obj := range []*unstructured.Unstructured{header, ingress} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
	return scaletozero.App{
		Namespace: s.ns, Name: app, IngressRoute: app, EntryPoint: "websecure", Interceptor: "interceptor",
		InterceptorRoute: route, Trigger: trigger, Max: replicas, Cooldown: 5,
	}, fixed
}

// interceptorProbe sends a request with the app's route header to a ready interceptor pod,
// the way the interceptor receives a request the route sends it.
func interceptorProbe(ctx context.Context, app scaletozero.App) error {
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		return err
	}
	selected, err := kube.CoreV1().Pods(interceptorNamespace).List(ctx, metav1.ListOptions{LabelSelector: interceptorSelector})
	if err != nil {
		return err
	}
	for _, p := range selected.Items {
		if p.Status.PodIP == "" || p.DeletionTimestamp != nil {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(p.Status.PodIP, interceptorProxyPort)+"/", nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-LoopScale-Route", app.Namespace+"/"+app.Name)
		resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Proto") == "" {
			return fmt.Errorf("interceptor pod %s answered %d without the app's X-Proto", p.Name, resp.StatusCode)
		}
		return nil
	}
	return fmt.Errorf("no interceptor pod matching %s in %s has an address", interceptorSelector, interceptorNamespace)
}

// interceptorPending sums the requests of the app's InterceptorRoute on every interceptor
// pod, from the add-on's /queue on the admin port the pod's KEDA_HTTP_ADMIN_PORT names. The
// key is taken to be the InterceptorRoute's namespace and name; a /queue where no pod holds
// that key is an error that lists the keys found, never a count of zero, so a wrong key fails
// the test instead of letting the InterceptorRoute go with requests in flight.
func interceptorPending(ctx context.Context, app scaletozero.App) (int64, error) {
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		return 0, err
	}
	pods, err := kube.CoreV1().Pods(interceptorNamespace).List(ctx, metav1.ListOptions{LabelSelector: interceptorSelector})
	if err != nil {
		return 0, err
	}
	key := app.Namespace + "/" + app.InterceptorRoute.GetName()
	var pending int64
	var found []string
	read, keyed := 0, false
	for _, p := range pods.Items {
		if p.Status.PodIP == "" || p.DeletionTimestamp != nil {
			continue
		}
		port := ""
		for _, c := range p.Spec.Containers {
			for _, e := range c.Env {
				if e.Name == "KEDA_HTTP_ADMIN_PORT" {
					port = e.Value
				}
			}
		}
		if port == "" {
			return 0, fmt.Errorf("interceptor pod %s sets no KEDA_HTTP_ADMIN_PORT", p.Name)
		}
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + net.JoinHostPort(p.Status.PodIP, port) + "/queue")
		if err != nil {
			return 0, err
		}
		var counts map[string]struct {
			Concurrency int `json:"Concurrency"`
		}
		err = json.NewDecoder(resp.Body).Decode(&counts)
		_ = resp.Body.Close()
		if err != nil {
			return 0, fmt.Errorf("interceptor pod %s answered an unreadable /queue: %w", p.Name, err)
		}
		if c, ok := counts[key]; ok {
			pending += int64(c.Concurrency)
			keyed = true
		}
		for k := range counts {
			found = append(found, p.Name+":"+k)
		}
		read++
	}
	if read == 0 {
		return 0, fmt.Errorf("no interceptor pod has an address")
	}
	if !keyed {
		return 0, fmt.Errorf("no interceptor pod counts requests under %q in /queue; keys found: %v", key, found)
	}
	return pending, nil
}

// drive calls step until it reports done, failing the test past d.
func drive(t *testing.T, what string, d time.Duration, step func(context.Context) (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var last error
	for {
		done, err := step(ctx)
		if done && err == nil {
			return
		}
		if err != nil {
			last = err
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: not done within %s; last error: %v", what, d, last)
		case <-time.After(time.Second):
		}
	}
}

// uids are the UIDs of the app's Deployment, Service and ScaledObject.
func uids(t *testing.T, ns, app string) [3]types.UID {
	t.Helper()
	ctx := context.Background()
	dep, svc := &appsv1.Deployment{}, &corev1.Service{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: app}, dep); err != nil {
		t.Fatal(err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: app}, svc); err != nil {
		t.Fatal(err)
	}
	so, err := scalebounds.ScaledObjectOf(ctx, admin, ns, app)
	if err != nil || so == nil {
		t.Fatalf("read the ScaledObject of %s/%s: %v", ns, app, err)
	}
	return [3]types.UID{dep.UID, svc.UID, so.GetUID()}
}

// onlyTheCanonicalScaledObject fails when the namespace holds any ScaledObject but the app's
// canonical one: the add-on made none of its own.
func onlyTheCanonicalScaledObject(t *testing.T, ns, app string) {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(scalebounds.ScaledObjectGVK.GroupVersion().WithKind("ScaledObjectList"))
	if err := admin.List(context.Background(), list, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	for _, so := range list.Items {
		if so.GetName() != scalebounds.ScaledObjectName(app) && so.GetName() != scalebounds.ScaledObjectName("load") {
			t.Fatalf("ScaledObject %s/%s exists beside the canonical %s", ns, so.GetName(), scalebounds.ScaledObjectName(app))
		}
	}
}

// scaledObjectSpec reads the canonical ScaledObject's minimum and its trigger types.
func scaledObjectSpec(t *testing.T, ns, app string) (minReplicas int64, triggers []string) {
	t.Helper()
	so, err := scalebounds.ScaledObjectOf(context.Background(), admin, ns, app)
	if err != nil || so == nil {
		t.Fatalf("read the ScaledObject of %s/%s: %v", ns, app, err)
	}
	minReplicas, _, _ = unstructured.NestedInt64(so.Object, "spec", "minReplicaCount")
	list, _, _ := unstructured.NestedSlice(so.Object, "spec", "triggers")
	for _, tr := range list {
		triggers = append(triggers, fmt.Sprint(tr.(map[string]any)["type"]))
	}
	return minReplicas, triggers
}

func interceptorRouteExists(t *testing.T, ns, app string) bool {
	t.Helper()
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(interceptorRouteGVK)
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: app}, route)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// A server at two replicas enters HTTP at zero and leaves it through its own ScaledObject
// (plan section 6.8). On the way in, the operator applies the InterceptorRoute, proves the
// interceptor routes the app, moves the route to the interceptor and, once every router serves
// that, writes minimum 0 with the HTTP trigger. KEDA takes the app to zero, and a request
// through Traefik wakes it by the operator's ScaledObject: the add-on makes no ScaledObject of
// its own. On the way out, the operator writes the fixed count again, waits for it, moves the
// route back to the app's Service and removes the InterceptorRoute. The Deployment, the Service
// and the ScaledObject keep their UIDs through both.
func TestHTTPAddonUsesOperatorScaledObject(t *testing.T) {
	s := scaledEnvironment(t, "httpzero")
	host := hostOf("httpzero")
	app, fixed := fixedServer(t, s, "web", host, 2)
	eventually(t, "the app runs its two replicas", 2*time.Minute, func() bool {
		dep := &appsv1.Deployment{}
		return admin.Get(context.Background(), client.ObjectKey{Namespace: s.ns, Name: "web"}, dep) == nil && dep.Status.ReadyReplicas == 2
	})
	before := uids(t, s.ns, "web")

	mode := scaletozero.Mode{Writer: s.w, Reader: operatorAPI, Chain: s.chain(), Routers: operatorRouters(t), Probe: interceptorProbe, Pending: interceptorPending}
	drive(t, "enter HTTP at zero", 5*time.Minute, func(ctx context.Context) (bool, error) { return mode.Enter(ctx, app) })

	if !interceptorRouteExists(t, s.ns, "web") {
		t.Fatal("the app is at HTTP at zero without its InterceptorRoute")
	}
	if minReplicas, triggers := scaledObjectSpec(t, s.ns, "web"); minReplicas != 0 || !contains(triggers, "external-push") {
		t.Fatalf("at HTTP at zero the ScaledObject has minimum %d and triggers %v, want 0 and the HTTP trigger", minReplicas, triggers)
	}
	if err := operatorRouters(t).ServesService(context.Background(), s.ns, "Host(`"+host+"`)", "websecure", "interceptor"); err != nil {
		t.Fatalf("at HTTP at zero the routers do not route the app to the interceptor: %v", err)
	}
	eventually(t, "KEDA takes the app to zero", 3*time.Minute, func() bool { return replicasOf(t, s.ns, "web") == 0 })
	onlyTheCanonicalScaledObject(t, s.ns, "web")

	resp, body := throughTraefik(t, host, "/", nil, 3*time.Minute)
	if resp.StatusCode != http.StatusOK || body != "ok\n" || resp.Header.Get("X-Proto") == "" {
		t.Fatalf("the request at zero got %d %q (X-Proto %q), want the app's own 200 ok", resp.StatusCode, body, resp.Header.Get("X-Proto"))
	}
	if n := replicasOf(t, s.ns, "web"); n < 1 {
		t.Fatalf("the app answered with %d replicas", n)
	}
	// The interceptor counted the request under the key the exit reads before it removes the
	// InterceptorRoute.
	if _, err := interceptorPending(context.Background(), app); err != nil {
		t.Fatalf("the interceptor's /queue after the request at zero: %v", err)
	}
	onlyTheCanonicalScaledObject(t, s.ns, "web")
	if got := uids(t, s.ns, "web"); got != before {
		t.Fatalf("entering HTTP at zero replaced an object: UIDs %v, were %v", got, before)
	}

	drive(t, "leave HTTP at zero", 5*time.Minute, func(ctx context.Context) (bool, error) { return mode.Leave(ctx, app, fixed) })

	if minReplicas, triggers := scaledObjectSpec(t, s.ns, "web"); minReplicas != 2 || contains(triggers, "external-push") {
		t.Fatalf("out of HTTP at zero the ScaledObject has minimum %d and triggers %v, want 2 without the HTTP trigger", minReplicas, triggers)
	}
	dep := &appsv1.Deployment{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: s.ns, Name: "web"}, dep); err != nil {
		t.Fatal(err)
	}
	if dep.Status.ReadyReplicas < 2 {
		t.Fatalf("out of HTTP at zero the app has %d ready replicas, want 2", dep.Status.ReadyReplicas)
	}
	if err := operatorRouters(t).ServesService(context.Background(), s.ns, "Host(`"+host+"`)", "websecure", "web"); err != nil {
		t.Fatalf("out of HTTP at zero the routers do not route the app to its Service: %v", err)
	}
	if interceptorRouteExists(t, s.ns, "web") {
		t.Fatal("out of HTTP at zero the InterceptorRoute is still there")
	}
	onlyTheCanonicalScaledObject(t, s.ns, "web")
	if got := uids(t, s.ns, "web"); got != before {
		t.Fatalf("leaving HTTP at zero replaced an object: UIDs %v, were %v", got, before)
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
