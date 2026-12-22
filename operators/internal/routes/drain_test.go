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

var (
	ingressRoutes   = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutes"}
	traefikServices = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "traefikservices"}
)

// cell is a cell with two router replicas, a and b, and the servers srv-r1 and srv-r2.
type cell struct {
	routers routes.Routers
	// installed is what each replica answers, by pod name; a missing pod does not answer.
	installed map[string]rawdata
	objects   []runtime.Object
}

type rawdata struct {
	Routers  map[string]map[string]any `json:"routers,omitempty"`
	Services map[string]map[string]any `json:"services,omitempty"`
}

func routerPod(name, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: routerNS, Name: name, Labels: map[string]string{"app.kubernetes.io/name": "traefik"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
	}
}

func server(name string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: name},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80}}},
	}
}

// ingressRoute routes app.example to the Service named backend, on port 80.
func ingressRoute(backend string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": appNamespace, "name": "app"},
		"spec": map[string]any{"routes": []any{map[string]any{
			"match": "Host(`app.example`)", "kind": "Rule",
			"services": []any{map[string]any{"name": backend, "port": int64(80)}},
		}}},
	}}
}

// installing is what a replica answers when it routes to the given servers, by Traefik's names.
func installing(servers ...string) rawdata {
	r := rawdata{Routers: map[string]map[string]any{}, Services: map[string]map[string]any{}}
	for _, s := range servers {
		name := appNamespace + "-" + s + "-80"
		r.Routers[appNamespace+"-app-"+s+"@kubernetescrd"] = map[string]any{"service": name, "status": "enabled"}
		r.Services[name+"@kubernetescrd"] = map[string]any{"status": "enabled"}
	}
	return r
}

func newCell(t *testing.T, objects ...runtime.Object) *cell {
	t.Helper()
	c := &cell{installed: map[string]rawdata{}}
	kube := fake.NewSimpleClientset(append([]runtime.Object{
		routerPod("traefik-a", "10.0.0.1"), routerPod("traefik-b", "10.0.0.2"), server("srv-r1"), server("srv-r2"),
	}, objects...)...)
	var dynObjects []runtime.Object
	for _, o := range objects {
		if u, ok := o.(*unstructured.Unstructured); ok {
			dynObjects = append(dynObjects, u)
		}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		ingressRoutes: "IngressRouteList", traefikServices: "TraefikServiceList",
	}, dynObjects...)
	c.routers = routes.Routers{Kube: kube, Dynamic: dyn, Namespace: routerNS, Selector: selector, Port: "9000",
		Fetch: func(_ context.Context, pod corev1.Pod) ([]byte, error) {
			r, ok := c.installed[pod.Name]
			if !ok {
				return nil, errors.New("connection refused")
			}
			return json.Marshal(r)
		}}
	return c
}

var r1 = roots.Root{Name: "srv-r1", Version: "v1", Resource: "services", State: roots.StateRetained}

func notDrained(t *testing.T, err error, why string) {
	t.Helper()
	if !errors.Is(err, routes.ErrRouted) || !strings.Contains(err.Error(), why) {
		t.Fatalf("srv-r1 was taken for drained (%v), want it routed: %s", err, why)
	}
}

// The desired route moved from srv-r1 to srv-r2. Replica a installed the move, replica b still
// holds srv-r1's service: srv-r1 is still routed until b drops it, even with no router of b
// naming it (the service of a weighted split, a router built later from it).
func TestRootInstalledOnOneReplicaIsStillRouted(t *testing.T) {
	c := newCell(t, ingressRoute("srv-r2"))
	c.installed["traefik-a"] = installing("srv-r2")
	b := installing("srv-r2")
	b.Services["app-srv-r1-80@kubernetescrd"] = map[string]any{"status": "enabled"}
	c.installed["traefik-b"] = b
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, r1), "traefik-b")
	c.installed["traefik-b"] = installing("srv-r2")
	if err := c.routers.Drained(context.Background(), appNamespace, r1); err != nil {
		t.Fatalf("srv-r1 once every replica installed the move: %v", err)
	}
}

// A replica that answers without the desired routes has not installed the move, whatever it
// lacks: its answer proves nothing about srv-r1.
func TestReplicaWithoutTheDesiredRoutesIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute("srv-r2"))
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing()
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, r1), "traefik-b has not installed")
}

// A replica that does not answer may still route to srv-r1.
func TestReplicaThatDoesNotAnswerIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute("srv-r2"))
	c.installed["traefik-a"] = installing("srv-r2")
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, r1), "traefik-b")
}

// A desired route that still names srv-r1 routes to it, whatever the replicas installed.
func TestDesiredRouteToTheRootIsNotDrained(t *testing.T) {
	c := newCell(t, ingressRoute("srv-r1"))
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, r1), "IngressRoute app/app")
}

// A weighted TraefikService that names srv-r1 routes to it.
func TestWeightedServiceToTheRootIsNotDrained(t *testing.T) {
	weighted := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "TraefikService",
		"metadata": map[string]any{"namespace": appNamespace, "name": "split"},
		"spec": map[string]any{"weighted": map[string]any{"services": []any{
			map[string]any{"name": "srv-r1", "port": int64(80), "weight": int64(1)},
			map[string]any{"name": "srv-r2", "port": int64(80), "weight": int64(9)},
		}}},
	}}
	c := newCell(t, ingressRoute("srv-r2"), weighted)
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, r1), "TraefikService app/split")
}

// A router replica's router that names srv-r1's service routes to it, even with the service
// itself missing from the replica's answer.
func TestReplicaRouterToTheRootIsStillRouted(t *testing.T) {
	c := newCell(t, ingressRoute("srv-r2"))
	c.installed["traefik-a"] = installing("srv-r2")
	b := installing("srv-r2")
	b.Routers["app-old@kubernetescrd"] = map[string]any{"service": "app-srv-r1-http", "status": "enabled"}
	c.installed["traefik-b"] = b
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, r1), "traefik-b")
}

// A router pod with no IP yet has not loaded a configuration: it will load the desired one.
func TestRouterPodWithoutAddressIsSkipped(t *testing.T) {
	pending := routerPod("traefik-c", "")
	pending.Status.Phase = corev1.PodPending
	c := newCell(t, ingressRoute("srv-r2"), pending)
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	if err := c.routers.Drained(context.Background(), appNamespace, r1); err != nil {
		t.Fatalf("a router pod without an address held the retirement: %v", err)
	}
}

// Only a Service is routed to; another root kind is never routed.
func TestRootThatIsNotAServiceIsNeverRouted(t *testing.T) {
	c := newCell(t, ingressRoute("srv-r1"))
	crt := roots.Root{Name: "srv-r1", Group: "cert-manager.io", Version: "v1", Resource: "certificates", State: roots.StateRetained}
	if err := c.routers.Drained(context.Background(), appNamespace, crt); err != nil {
		t.Fatalf("a Certificate root was taken for routed: %v", err)
	}
}

// Traefik follows references across namespaces in a cell (allowCrossNamespace): an
// IngressRoute of another namespace that names srv-r1 in the roots' namespace routes to it.
func TestCrossNamespaceRouteToTheRootIsNotDrained(t *testing.T) {
	other := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": "other", "name": "borrowed"},
		"spec": map[string]any{"routes": []any{map[string]any{
			"match": "Host(`other.example`)", "kind": "Rule",
			"services": []any{map[string]any{"name": "srv-r1", "namespace": appNamespace, "port": int64(80)}},
		}}},
	}}
	c := newCell(t, ingressRoute("srv-r2"), other)
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, r1), "IngressRoute other/borrowed")
}

// Only the roots' namespace's routes are required installed: another namespace's route the
// replicas have not installed (a Service with no endpoints, say) does not hold srv-r1.
func TestOtherNamespacesRoutesAreNotRequiredInstalled(t *testing.T) {
	other := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": "other", "name": "broken"},
		"spec": map[string]any{"routes": []any{map[string]any{
			"match": "Host(`other.example`)", "kind": "Rule",
			"services": []any{map[string]any{"name": "web", "port": int64(80)}},
		}}},
	}}
	c := newCell(t, ingressRoute("srv-r2"), other)
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	if err := c.routers.Drained(context.Background(), appNamespace, r1); err != nil {
		t.Fatalf("another namespace's route held srv-r1's retirement: %v", err)
	}
}
