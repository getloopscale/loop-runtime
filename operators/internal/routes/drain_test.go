// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

const (
	appNamespace = "app"
	routerNS     = "traefik"
	selector     = "app.kubernetes.io/name=traefik"
)

// cell is a cell with two router replicas, traefik-a and traefik-b.
type cell struct {
	routers routes.Routers
	// installed is what each replica answers, by pod name; a missing pod does not answer.
	installed map[string]rawdata
	// fetches counts the reads of the replicas.
	fetches int
}

type rawdata struct {
	Services map[string]any `json:"services"`
}

func routerPod(name, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: routerNS, Name: name, Labels: map[string]string{"app.kubernetes.io/name": "traefik"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
	}
}

func object(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": kind,
		"metadata": map[string]any{"namespace": namespace, "name": name},
		"spec":     spec,
	}}
}

func ref(name string, extra ...string) map[string]any {
	m := map[string]any{"name": name, "port": int64(80)}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i]] = extra[i+1]
	}
	return m
}

// ingressRoute routes app.example in namespace to the services refs.
func ingressRoute(namespace, name string, refs ...map[string]any) *unstructured.Unstructured {
	services := make([]any, len(refs))
	for i, r := range refs {
		services[i] = r
	}
	return object("IngressRoute", namespace, name, map[string]any{"routes": []any{map[string]any{
		"match": "Host(`app.example`)", "kind": "Rule", "services": services,
	}}})
}

// built is a service a replica built from Services of the app namespace, under the key Traefik
// gives it (the route's own name for a route with one service).
func built(services ...string) map[string]any {
	sources := []any{}
	for _, s := range services {
		sources = append(sources, map[string]any{"version": "v1", "kind": "Service", "namespace": appNamespace, "name": s, "path": "/spec/ports/0"})
	}
	return map[string]any{
		"status":       "enabled",
		"loadBalancer": map[string]any{"servers": []any{map[string]any{"url": "http://10.1.0.1:8080"}}},
		"metadata":     map[string]any{"kubernetes": map[string]any{"sources": sources}},
	}
}

// installing is what a replica answers when it built one service from each Service.
func installing(services ...string) rawdata {
	r := rawdata{Services: map[string]any{}}
	for _, s := range services {
		r.Services[appNamespace+"-app-"+s+"-0123456789abcdef@kubernetescrd"] = built(s)
	}
	return r
}

func newCell(t *testing.T, objects ...runtime.Object) *cell {
	t.Helper()
	c := &cell{installed: map[string]rawdata{}}
	kube := fake.NewSimpleClientset(routerPod("traefik-a", "10.0.0.1"), routerPod("traefik-b", "10.0.0.2"))
	var dynObjects []runtime.Object
	for _, o := range objects {
		if p, ok := o.(*corev1.Pod); ok {
			if _, err := kube.CoreV1().Pods(p.Namespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		dynObjects = append(dynObjects, o)
	}
	gvr := func(r string) schema.GroupVersionResource {
		return schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: r}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gvr("ingressroutes"): "IngressRouteList", gvr("traefikservices"): "TraefikServiceList", gvr("middlewares"): "MiddlewareList",
	}, dynObjects...)
	c.routers = routes.Routers{Kube: kube, Dynamic: dyn, Namespace: routerNS, Selector: selector, Port: "9001",
		Fetch: func(_ context.Context, pod corev1.Pod) ([]byte, error) {
			c.fetches++
			r, ok := c.installed[pod.Name]
			if !ok {
				return nil, errors.New("connection refused")
			}
			return json.Marshal(r)
		}}
	return c
}

var r1 = roots.Root{Name: "srv-r1", Version: "v1", Resource: "services", State: roots.StateRetained}

func (c *cell) drained() error { return c.routers.Drained(context.Background(), appNamespace, r1) }

func notDrained(t *testing.T, err error, why string) {
	t.Helper()
	if !errors.Is(err, routes.ErrRouted) || !strings.Contains(err.Error(), why) {
		t.Fatalf("srv-r1 was taken for drained (%v), want it routed: %s", err, why)
	}
}

// The desired route moved from srv-r1 to srv-r2. Replica a installed the move; replica b still
// builds a service from srv-r1, under the route's own name, as Traefik names the service of a
// route with one service. srv-r1 is routed until b drops it.
func TestRootInstalledOnOneReplicaIsStillRouted(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	c.installed["traefik-a"] = installing("srv-r2")
	b := installing("srv-r2")
	b.Services["app-app-fedcba9876543210@kubernetescrd"] = built("srv-r1")
	c.installed["traefik-b"] = b
	notDrained(t, c.drained(), "traefik/traefik-b installs srv-r1")
	c.installed["traefik-b"] = installing("srv-r2")
	if err := c.drained(); err != nil {
		t.Fatalf("srv-r1 once every replica installed the move: %v", err)
	}
}

// A replica that answers without the desired routes has not loaded them: what it lacks proves
// nothing about srv-r1.
func TestReplicaWithoutTheDesiredRoutesIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing()
	notDrained(t, c.drained(), "traefik/traefik-b has not installed the routes to Service app/srv-r2")
}

// A replica that still builds a service from a Service no route leads to lags behind the routes,
// and may yet install the ones between, srv-r1's among them.
func TestReplicaWhoseRoutesLagIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2", "srv-r0")
	notDrained(t, c.drained(), "traefik/traefik-b still installs Service app/srv-r0")
}

// The routes lead to srv-r2 through TraefikService split. Replica b still has the split of an
// earlier revision, to srv-r0: the TraefikService has the same name, but b has not installed
// the Service it leads to now.
func TestRouteThroughATraefikServiceIsRequiredInstalled(t *testing.T) {
	split := object("TraefikService", appNamespace, "split", map[string]any{"weighted": map[string]any{"services": []any{ref("srv-r2")}}})
	c := newCell(t, ingressRoute(appNamespace, "app", ref("split", "kind", "TraefikService")), split)
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing()
	notDrained(t, c.drained(), "traefik/traefik-b has not installed the routes to Service app/srv-r2")
	c.installed["traefik-b"] = installing("srv-r0")
	notDrained(t, c.drained(), "traefik/traefik-b has not installed the routes to Service app/srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	if err := c.drained(); err != nil {
		t.Fatalf("srv-r1 once every replica installed the split to srv-r2: %v", err)
	}
}

// A service built from srv-r1 counts whatever its status: a replica that disabled it may
// enable it again once its endpoints change.
func TestDisabledServiceOfTheRootIsStillInstalled(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	c.installed["traefik-a"] = installing("srv-r2")
	b := installing("srv-r2")
	old := built("srv-r1")
	old["status"] = "disabled"
	b.Services["app-app-fedcba9876543210@kubernetescrd"] = old
	c.installed["traefik-b"] = b
	notDrained(t, c.drained(), "traefik/traefik-b installs srv-r1")
}

// A replica that does not answer may still route to srv-r1.
func TestReplicaThatDoesNotAnswerIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	c.installed["traefik-a"] = installing("srv-r2")
	notDrained(t, c.drained(), "router pod traefik/traefik-b did not answer")
}

// A replica that builds a service of the Kubernetes provider without saying from which Service
// cannot be told apart from one built from srv-r1.
func TestReplicaThatDoesNotNameItsServicesIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	c.installed["traefik-a"] = installing("srv-r2")
	b := installing("srv-r2")
	b.Services["app-app-fedcba9876543210@kubernetescrd"] = map[string]any{"status": "enabled", "loadBalancer": map[string]any{}}
	c.installed["traefik-b"] = b
	notDrained(t, c.drained(), "does not say which Service it built service app-app-fedcba9876543210@kubernetescrd from")
}

// Every way a routing object of any namespace can name srv-r1 holds it, before any replica is
// read: the routing object itself routes to it.
func TestRoutingObjectToTheRootIsNotDrained(t *testing.T) {
	cross := ref("srv-r1", "namespace", appNamespace)
	for _, tc := range []struct {
		name string
		obj  *unstructured.Unstructured
		why  string
	}{
		{"IngressRoute", ingressRoute(appNamespace, "app", ref("srv-r1")), "IngressRoute app/app routes to srv-r1"},
		{"IngressRoute of another namespace", ingressRoute("other", "borrowed", cross), "IngressRoute other/borrowed routes to srv-r1"},
		{"weighted", object("TraefikService", appNamespace, "w", map[string]any{"weighted": map[string]any{"services": []any{ref("srv-r1")}}}), "TraefikService app/w routes"},
		{"mirroring", object("TraefikService", appNamespace, "m", map[string]any{"mirroring": ref("srv-r1")}), "TraefikService app/m routes"},
		{"mirror", object("TraefikService", appNamespace, "mm", map[string]any{"mirroring": map[string]any{"name": "srv-r2", "port": int64(80), "mirrors": []any{ref("srv-r1")}}}), "TraefikService app/mm routes"},
		{"failover service", object("TraefikService", appNamespace, "fs", map[string]any{"failover": map[string]any{"service": ref("srv-r1"), "fallback": ref("srv-r2")}}), "TraefikService app/fs routes"},
		{"failover fallback", object("TraefikService", appNamespace, "ff", map[string]any{"failover": map[string]any{"service": ref("srv-r2"), "fallback": ref("srv-r1")}}), "TraefikService app/ff routes"},
		{"highest random weight", object("TraefikService", "other", "hrw", map[string]any{"highestRandomWeight": map[string]any{"services": []any{cross}}}), "TraefikService other/hrw routes"},
		{"errors page", object("Middleware", appNamespace, "errors", map[string]any{"errors": map[string]any{"status": []any{"500"}, "service": ref("srv-r1")}}), "Middleware app/errors routes"},
		{"tap request", object("Middleware", appNamespace, "tapreq", map[string]any{"tap": map[string]any{"request": map[string]any{"service": ref("srv-r1")}}}), "Middleware app/tapreq routes"},
		{"tap response", object("Middleware", "other", "tapres", map[string]any{"tap": map[string]any{"response": map[string]any{"service": cross}}}), "Middleware other/tapres routes"},
		{"provider name", ingressRoute("other", "byname", map[string]any{"name": "app-srv-r1-80@kubernetescrd"}), "IngressRoute other/byname routes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCell(t, tc.obj)
			c.installed["traefik-a"] = installing()
			c.installed["traefik-b"] = installing()
			notDrained(t, c.drained(), tc.why)
			if c.fetches != 0 {
				t.Fatalf("the replicas were read %d times: the routing object alone holds srv-r1", c.fetches)
			}
		})
	}
}

// Only the routes of every namespace that lead to the roots' namespace are required installed:
// another namespace's route that the replicas have not installed (to a Service with no
// endpoints, say) does not hold srv-r1.
func TestOtherNamespacesRoutesAreNotRequiredInstalled(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")), ingressRoute("other", "broken", ref("web")))
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	if err := c.drained(); err != nil {
		t.Fatalf("another namespace's route held srv-r1's retirement: %v", err)
	}
}

// A router pod with no address yet serves nothing: it will load the routes of when it starts.
func TestRouterPodWithoutAddressIsSkipped(t *testing.T) {
	pending := routerPod("traefik-c", "")
	pending.Status.Phase = corev1.PodPending
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")), pending)
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	if err := c.drained(); err != nil {
		t.Fatalf("a router pod without an address held the retirement: %v", err)
	}
}

// A cell whose router pods have no address to read has shown nothing: srv-r1 is not drained.
func TestNoRouterPodToReadIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	pods := c.routers.Kube.CoreV1().Pods(routerNS)
	for _, name := range []string{"traefik-a", "traefik-b"} {
		p, err := pods.Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		p.Status.PodIP = ""
		if _, err := pods.UpdateStatus(context.Background(), p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	notDrained(t, c.drained(), "no router pod matching")
}

// Only a Service is routed to; another root kind is never routed.
func TestRootThatIsNotAServiceIsNeverRouted(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r1")))
	crt := roots.Root{Name: "srv-r1", Group: "cert-manager.io", Version: "v1", Resource: "certificates", State: roots.StateRetained}
	if err := c.routers.Drained(context.Background(), appNamespace, crt); err != nil {
		t.Fatalf("a Certificate root was taken for routed: %v", err)
	}
}

// Traefik builds every TraefikService, whether a route leads to it or not: a split the routes
// moved away from (to the scale-to-zero interceptor, say) keeps its Services installed. A replica
// that installs them has converged, and does not hold srv-r1.
func TestUnroutedTraefikServiceIsRequiredInstalled(t *testing.T) {
	split := object("TraefikService", appNamespace, "split", map[string]any{"weighted": map[string]any{"services": []any{ref("stable"), ref("canary")}}})
	c := newCell(t, ingressRoute(appNamespace, "app", ref("interceptor", "namespace", "keda")), split)
	c.installed["traefik-a"] = installing("stable", "canary")
	c.installed["traefik-b"] = installing("stable", "canary")
	if err := c.drained(); err != nil {
		t.Fatalf("srv-r1 once every replica installed the unrouted split: %v", err)
	}
	c.installed["traefik-b"] = installing("stable")
	notDrained(t, c.drained(), "traefik/traefik-b has not installed the routes to Service app/canary")
}

// A service of the Kubernetes provider whose metadata names no source cannot be told apart from
// one built from srv-r1.
func TestReplicaWithEmptySourcesIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	c.installed["traefik-a"] = installing("srv-r2")
	b := installing("srv-r2")
	b.Services["app-app-fedcba9876543210@kubernetescrd"] = built()
	c.installed["traefik-b"] = b
	notDrained(t, c.drained(), "does not say which Service it built service app-app-fedcba9876543210@kubernetescrd from")
}
