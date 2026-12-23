// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// rawWeighted is a replica's runtime configuration with TraefikService app/split weighing its
// children as weights says (child name to weight, nil for none), each child built from the
// Service of the same name, under safe names, with one endpoint ready. Router app-web routes
// Host(`web`) to the weighted service at priority 20, over router app-web-stable, of the same
// rule at priority 10, straight to srv-r1.
func rawWeighted(t *testing.T, weights map[string]*int64, mutate func(map[string]any)) []byte {
	t.Helper()
	var children []any
	services := map[string]any{}
	for svc, w := range weights {
		key := "app-split-wrr-" + svc
		child := map[string]any{"name": key}
		if w != nil {
			child["weight"] = *w
		}
		children = append(children, child)
		services[key+"@kubernetescrd"] = map[string]any{"status": "enabled",
			"loadBalancer": map[string]any{"servers": []any{map[string]any{"url": "http://10.0.0.1:8080"}}},
			"metadata": map[string]any{"kubernetes": map[string]any{"sources": []any{
				map[string]any{"version": "v1", "kind": "Service", "namespace": "app", "name": svc},
				map[string]any{"group": "traefik.io", "version": "v1alpha1", "kind": "TraefikService", "namespace": "app", "name": "split", "path": "/spec/weighted/services/0"},
			}}}}
	}
	services["app-split@kubernetescrd"] = map[string]any{"status": "enabled", "weighted": map[string]any{"services": children},
		"usedBy": []any{"app-web@kubernetescrd"},
		"metadata": map[string]any{"kubernetes": map[string]any{"sources": []any{
			map[string]any{"group": "traefik.io", "version": "v1alpha1", "kind": "TraefikService", "namespace": "app", "name": "split", "path": "/spec"},
		}}}}
	routers := map[string]any{
		"app-web@kubernetescrd": map[string]any{"rule": "Host(`web`)", "priority": 20, "service": "app-split",
			"status": "enabled", "using": []any{"websecure"}},
		"app-web-stable@kubernetescrd": map[string]any{"rule": "Host(`web`)", "priority": 10, "service": "app-srv-r1-80",
			"status": "enabled", "using": []any{"websecure"}},
	}
	c := map[string]any{"services": services, "routers": routers}
	if mutate != nil {
		mutate(c)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// service and router are the entries of a configuration rawWeighted built.
func service(c map[string]any, key string) map[string]any {
	return c["services"].(map[string]any)[key].(map[string]any)
}

func router(c map[string]any, key string) map[string]any {
	return c["routers"].(map[string]any)[key].(map[string]any)
}

func ptr(v int64) *int64 { return &v }

// readyAll: every Service rawWeighted builds has its endpoint 10.0.0.1 ready.
var readyAll = map[string]map[string]bool{"srv-r1": {"10.0.0.1:8080": true}, "srv-r2": {"10.0.0.1:8080": true}}

// A replica serves the weights of the TraefikService's children by the Service each child was
// built from, a child of weight zero included, whatever Traefik named the children.
func TestServedWeightsGoByTheServicesOfTheChildren(t *testing.T) {
	raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, nil)
	got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll)
	if err != nil || !maps.Equal(got, map[string]int64{"srv-r1": 80, "srv-r2": 20}) {
		t.Fatalf("servedWeights = %v, %v; want srv-r1 80 and srv-r2 20", got, err)
	}
	raw = rawWeighted(t, map[string]*int64{"srv-r1": ptr(100), "srv-r2": ptr(0)}, nil)
	if got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll); err != nil || got["srv-r2"] != 0 || len(got) != 2 {
		t.Fatalf("servedWeights = %v, %v; want srv-r2 at 0 among two", got, err)
	}
	// Traefik weighs a child without a weight 1.
	raw = rawWeighted(t, map[string]*int64{"srv-r1": nil}, nil)
	if got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll); err != nil || got["srv-r1"] != 1 {
		t.Fatalf("servedWeights = %v, %v; want srv-r1 at 1", got, err)
	}
}

// A replica that has not built the weighted service, built it disabled, or built a child it
// cannot tie to one Service serves nothing the canary can certify.
func TestReplicaThatCannotShowItsWeightsServesNone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"no weighted service", func(c map[string]any) { delete(c["services"].(map[string]any), "app-split@kubernetescrd") }, "no weighted service built"},
		{"disabled", func(c map[string]any) { service(c, "app-split@kubernetescrd")["status"] = "disabled" }, "is disabled"},
		{"child not built", func(c map[string]any) { delete(c["services"].(map[string]any), "app-split-wrr-srv-r1@kubernetescrd") }, "names a service app-split-wrr-srv-r1 it did not build"},
		{"child of no Service", func(c map[string]any) {
			service(c, "app-split-wrr-srv-r1@kubernetescrd")["metadata"] = map[string]any{}
		}, "was not built from one Service"},
		{"another TraefikService", func(c map[string]any) {
			service(c, "app-split@kubernetescrd")["metadata"].(map[string]any)["kubernetes"].(map[string]any)["sources"].([]any)[0].(map[string]any)["name"] = "other"
		}, "no weighted service built"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, tc.mutate)
			got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("servedWeights = %v, %v; want an error with %q", got, err, tc.want)
			}
		})
	}
}

// Weights a replica holds but routes no traffic through are not served: the weighted service
// must be used by an enabled route that no other enabled route of the same rule outranks, or
// the stable route carries everything while the weights read right.
func TestWeightsNoRouteCarriesAreNotServed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"no route uses it", func(c map[string]any) { delete(service(c, "app-split@kubernetescrd"), "usedBy") }, "no enabled route"},
		{"its route is gone", func(c map[string]any) { delete(c["routers"].(map[string]any), "app-web@kubernetescrd") }, "no enabled route"},
		{"its route is disabled", func(c map[string]any) { router(c, "app-web@kubernetescrd")["status"] = "disabled" }, "no enabled route"},
		{"the stable route outranks it", func(c map[string]any) { router(c, "app-web-stable@kubernetescrd")["priority"] = 30 }, "outranks"},
		{"the stable route ties with it", func(c map[string]any) { router(c, "app-web-stable@kubernetescrd")["priority"] = 20 }, "outranks"},
		{"its route serves another host", func(c map[string]any) { router(c, "app-web@kubernetescrd")["rule"] = "Host(`other`)" }, "no enabled route of rule"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, tc.mutate)
			got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("servedWeights = %v, %v; want an error with %q", got, err, tc.want)
			}
		})
	}
	// A weighted route on another entry point than the promoted traffic's carries none of it.
	raw0 := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, func(c map[string]any) {
		router(c, "app-web@kubernetescrd")["using"] = []any{"web"}
	})
	if _, err := servedWeights(raw0, "app", "split", "Host(`web`)", "websecure", readyAll); err == nil || !strings.Contains(err.Error(), "no enabled route") {
		t.Fatalf("a weighted route on entry point web served the promoted traffic of websecure: %v", err)
	}
	// A route of the same rule on another entry point does not compete.
	raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, func(c map[string]any) {
		router(c, "app-web-stable@kubernetescrd")["priority"] = 30
		router(c, "app-web-stable@kubernetescrd")["using"] = []any{"web"}
	})
	if _, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll); err != nil {
		t.Fatalf("a route on another entry point blocked the weights: %v", err)
	}
}

// A Service of nonzero weight whose endpoints are all terminating (Traefik keeps them fenced,
// and its balancer answers 503 when no server is left) does not serve its share. A Service of
// weight zero gets no traffic, so its endpoints do not matter.
func TestServiceWithOnlyTerminatingEndpointsServesNothing(t *testing.T) {
	fence := func(child string) func(map[string]any) {
		return func(c map[string]any) {
			service(c, child)["loadBalancer"] = map[string]any{"servers": []any{map[string]any{"url": "http://10.0.0.1:8080", "fenced": true}}}
		}
	}
	raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, fence("app-split-wrr-srv-r2@kubernetescrd"))
	if got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll); err == nil || !strings.Contains(err.Error(), "no usable endpoint") {
		t.Fatalf("servedWeights = %v, %v; want srv-r2 without a usable endpoint", got, err)
	}
	raw = rawWeighted(t, map[string]*int64{"srv-r1": ptr(100), "srv-r2": ptr(0)}, fence("app-split-wrr-srv-r2@kubernetescrd"))
	if _, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll); err != nil {
		t.Fatalf("a fenced Service of weight zero blocked the weights: %v", err)
	}
}

// A replica that still holds an address whose endpoint is gone from the Service (it has not
// installed the last EndpointSlice change) does not serve the Service's share, even though
// Traefik does not mark the address fenced.
func TestServerOfAnEndpointNoLongerReadyServesNothing(t *testing.T) {
	raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, nil)
	ready := map[string]map[string]bool{"srv-r1": {"10.0.0.1:8080": true}, "srv-r2": {"10.0.0.9:8080": true}}
	if got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", ready); err == nil || !strings.Contains(err.Error(), "no usable endpoint") {
		t.Fatalf("servedWeights = %v, %v; want srv-r2 without a usable endpoint", got, err)
	}
	// The address is ready on another port: a pod that reused the address does not listen
	// where the replica sends.
	ready = map[string]map[string]bool{"srv-r1": {"10.0.0.1:8080": true}, "srv-r2": {"10.0.0.1:9090": true}}
	if got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", ready); err == nil || !strings.Contains(err.Error(), "no usable endpoint") {
		t.Fatalf("servedWeights = %v, %v; want srv-r2 without a usable endpoint on its port", got, err)
	}
	// One server of the Service is ready and another is gone: the replica still sends part of
	// the share to the one that is gone.
	raw = rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, func(c map[string]any) {
		service(c, "app-split-wrr-srv-r2@kubernetescrd")["loadBalancer"] = map[string]any{"servers": []any{
			map[string]any{"url": "http://10.0.0.1:8080"}, map[string]any{"url": "http://10.0.0.5:8080"}}}
	})
	if got, err := servedWeights(raw, "app", "split", "Host(`web`)", "websecure", readyAll); err == nil || !strings.Contains(err.Error(), "no usable endpoint") {
		t.Fatalf("servedWeights = %v, %v; want srv-r2 refused with a server that is gone", got, err)
	}
}

// The ready endpoints of a Service of nonzero weight are those its EndpointSlices mark ready
// and not terminating; a Service of nonzero weight with none serves nothing, and a Service of
// weight zero is not read.
func TestReadyEndpointsAreTheReadyOnes(t *testing.T) {
	yes, no := true, false
	port := int32(8080)
	slice := func(service string, eps ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
		return &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: service + "-x", Labels: map[string]string{discoveryv1.LabelServiceName: service}},
			Endpoints:  eps,
			Ports:      []discoveryv1.EndpointPort{{Port: &port}},
		}
	}
	kube := fake.NewClientset(
		slice("srv-r1",
			discoveryv1.Endpoint{Addresses: []string{"10.0.0.1"}},
			discoveryv1.Endpoint{Addresses: []string{"10.0.0.2"}, Conditions: discoveryv1.EndpointConditions{Ready: &no}},
			discoveryv1.Endpoint{Addresses: []string{"10.0.0.3"}, Conditions: discoveryv1.EndpointConditions{Ready: &yes, Terminating: &yes}}),
		slice("srv-r2", discoveryv1.Endpoint{Addresses: []string{"10.0.0.4"}, Conditions: discoveryv1.EndpointConditions{Ready: &no}}),
	)
	r := Routers{Kube: kube}
	got, err := r.readyEndpoints(context.Background(), "app", map[string]int64{"srv-r1": 80, "srv-r2": 0})
	if err != nil || !maps.Equal(got["srv-r1"], map[string]bool{"10.0.0.1:8080": true}) || got["srv-r2"] != nil {
		t.Fatalf("readyEndpoints = %v, %v; want only 10.0.0.1:8080 of srv-r1", got, err)
	}
	if _, err := r.readyEndpoints(context.Background(), "app", map[string]int64{"srv-r1": 80, "srv-r2": 20}); err == nil || !strings.Contains(err.Error(), "no ready endpoint") {
		t.Fatalf("readyEndpoints with srv-r2 at 20 = %v, want no ready endpoint", err)
	}
}
