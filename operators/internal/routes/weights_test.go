// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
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

// A replica serves the weights of the TraefikService's children by the Service each child was
// built from, a child of weight zero included, whatever Traefik named the children.
func TestServedWeightsGoByTheServicesOfTheChildren(t *testing.T) {
	raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, nil)
	got, err := servedWeights(raw, "app", "split")
	if err != nil || !maps.Equal(got, map[string]int64{"srv-r1": 80, "srv-r2": 20}) {
		t.Fatalf("servedWeights = %v, %v; want srv-r1 80 and srv-r2 20", got, err)
	}
	raw = rawWeighted(t, map[string]*int64{"srv-r1": ptr(100), "srv-r2": ptr(0)}, nil)
	if got, err := servedWeights(raw, "app", "split"); err != nil || got["srv-r2"] != 0 || len(got) != 2 {
		t.Fatalf("servedWeights = %v, %v; want srv-r2 at 0 among two", got, err)
	}
	// Traefik weighs a child without a weight 1.
	raw = rawWeighted(t, map[string]*int64{"srv-r1": nil}, nil)
	if got, err := servedWeights(raw, "app", "split"); err != nil || got["srv-r1"] != 1 {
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
			got, err := servedWeights(raw, "app", "split")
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, tc.mutate)
			got, err := servedWeights(raw, "app", "split")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("servedWeights = %v, %v; want an error with %q", got, err, tc.want)
			}
		})
	}
	// A route of the same rule on another entry point does not compete.
	raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, func(c map[string]any) {
		router(c, "app-web-stable@kubernetescrd")["priority"] = 30
		router(c, "app-web-stable@kubernetescrd")["using"] = []any{"web"}
	})
	if _, err := servedWeights(raw, "app", "split"); err != nil {
		t.Fatalf("a route on another entry point blocked the weights: %v", err)
	}
}

// A Service of nonzero weight whose endpoints are all terminating (Traefik keeps them fenced,
// and its balancer answers 503 when no server is left) does not serve its share. A Service of
// weight zero gets no traffic, so its endpoints do not matter.
func TestServiceWithOnlyTerminatingEndpointsServesNothing(t *testing.T) {
	fence := func(child string) func(map[string]any) {
		return func(c map[string]any) {
			service(c, child)["loadBalancer"] = map[string]any{"servers": []any{map[string]any{"url": "http://10.0.0.2:8080", "fenced": true}}}
		}
	}
	raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, fence("app-split-wrr-srv-r2@kubernetescrd"))
	if got, err := servedWeights(raw, "app", "split"); err == nil || !strings.Contains(err.Error(), "no usable endpoint") {
		t.Fatalf("servedWeights = %v, %v; want srv-r2 without a usable endpoint", got, err)
	}
	raw = rawWeighted(t, map[string]*int64{"srv-r1": ptr(100), "srv-r2": ptr(0)}, fence("app-split-wrr-srv-r2@kubernetescrd"))
	if _, err := servedWeights(raw, "app", "split"); err != nil {
		t.Fatalf("a fenced Service of weight zero blocked the weights: %v", err)
	}
}
