// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"encoding/json"
	"testing"
)

// rawRouted is a replica's runtime configuration where router app-web routes Host(`web`) on
// websecure to the service built from Service app/web, with its server at 10.0.0.1:8080, and
// service app-interceptor-8080 is built from the ExternalName Service app/interceptor.
func rawRouted(t *testing.T, mutate func(map[string]any)) []byte {
	t.Helper()
	built := func(name, url string) map[string]any {
		return map[string]any{"status": "enabled",
			"loadBalancer": map[string]any{"servers": []any{map[string]any{"url": url}}},
			"metadata": map[string]any{"kubernetes": map[string]any{"sources": []any{
				map[string]any{"version": "v1", "kind": "Service", "namespace": "app", "name": name},
			}}}}
	}
	c := map[string]any{
		"services": map[string]any{
			"app-web-8080@kubernetescrd":         built("web", "http://10.0.0.1:8080"),
			"app-interceptor-8080@kubernetescrd": built("interceptor", "http://keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local:8080"),
		},
		"routers": map[string]any{
			"app-web@kubernetescrd": map[string]any{"rule": "Host(`web`)", "service": "app-web-8080",
				"status": "enabled", "using": []any{"websecure"}},
		},
	}
	if mutate != nil {
		mutate(c)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

var webReady = map[string]bool{"10.0.0.1:8080": true}

func TestRouteLeadsToTheServiceItWasBuiltFrom(t *testing.T) {
	if err := routedTo(rawRouted(t, nil), "app", "Host(`web`)", "websecure", "web", webReady); err != nil {
		t.Fatalf("the route to web is not served: %v", err)
	}
	if err := routedTo(rawRouted(t, nil), "app", "Host(`web`)", "websecure", "interceptor", nil); err == nil {
		t.Fatal("a route to web was taken for a route to the interceptor")
	}
}

// The interceptor's Service is an ExternalName: it has no endpoints, and its route is served
// once the router uses the service built from it.
func TestRouteToAnExternalNameServiceNeedsNoEndpoint(t *testing.T) {
	raw := rawRouted(t, func(c map[string]any) {
		router(c, "app-web@kubernetescrd")["service"] = "app-interceptor-8080"
	})
	if err := routedTo(raw, "app", "Host(`web`)", "websecure", "interceptor", nil); err != nil {
		t.Fatalf("the route to the interceptor is not served: %v", err)
	}
}

// A replica that has not installed the route yet, or installed it disabled, or on another entry
// point, does not serve it.
func TestRouteNotInstalledIsNotServed(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"no router":         func(c map[string]any) { delete(c["routers"].(map[string]any), "app-web@kubernetescrd") },
		"router disabled":   func(c map[string]any) { router(c, "app-web@kubernetescrd")["status"] = "disabled" },
		"other entry point": func(c map[string]any) { router(c, "app-web@kubernetescrd")["using"] = []any{"web"} },
		"service disabled":  func(c map[string]any) { service(c, "app-web-8080@kubernetescrd")["status"] = "disabled" },
		"service not built": func(c map[string]any) { delete(c["services"].(map[string]any), "app-web-8080@kubernetescrd") },
		"server not ready": func(c map[string]any) {
			service(c, "app-web-8080@kubernetescrd")["loadBalancer"] = map[string]any{"servers": []any{map[string]any{"url": "http://10.0.0.9:8080"}}}
		},
		"server fenced only": func(c map[string]any) {
			service(c, "app-web-8080@kubernetescrd")["loadBalancer"] = map[string]any{"servers": []any{map[string]any{"url": "http://10.0.0.1:8080", "fenced": true}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := routedTo(rawRouted(t, mutate), "app", "Host(`web`)", "websecure", "web", webReady); err == nil {
				t.Fatal("served")
			}
		})
	}
}

// A router of the same rule that ranks higher wins, so the route the operator wrote is not
// what the replica serves; two of the same rank cannot be told apart.
func TestOutrankedRouteIsNotServed(t *testing.T) {
	for name, priority := range map[string]int64{"higher": 100, "same": int64(len("Host(`web`)"))} {
		t.Run(name, func(t *testing.T) {
			raw := rawRouted(t, func(c map[string]any) {
				c["routers"].(map[string]any)["other-web@kubernetescrd"] = map[string]any{"rule": "Host(`web`)", "priority": priority,
					"service": "app-interceptor-8080", "status": "enabled", "using": []any{"websecure"}}
			})
			if err := routedTo(raw, "app", "Host(`web`)", "websecure", "web", webReady); err == nil {
				t.Fatal("served")
			}
		})
	}
}
