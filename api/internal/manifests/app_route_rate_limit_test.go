// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// routesOf renders input and returns every IngressRoute it holds.
func routesOf(t *testing.T, input RenderInput) []traefikIngressRoute {
	t.Helper()
	docs, err := RenderDocs(input)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var routes []traefikIngressRoute
	for _, doc := range docs {
		if doc.Kind != "IngressRoute" {
			continue
		}
		var route traefikIngressRoute
		if err := sigsyaml.Unmarshal([]byte(doc.YAML), &route); err != nil {
			t.Fatalf("decode IngressRoute %s: %v", doc.Name, err)
		}
		routes = append(routes, route)
	}
	return routes
}

// Every public route of an app, its platform host and each custom domain, counts requests
// per client with the cell's shared rate-limit middleware (getloopscale/loop-runtime#677),
// and with nothing else: no middleware that sets headers (the per-request CSP nonce of #59)
// and no buffering one, which would hold a streamed response until it ends.
func TestAppRoutesAreRateLimitedPerClient(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{{
		Name:     "api",
		Type:     "server",
		Port:     8080,
		ImageRef: "reg:5000/acme/webapp:abc123",
		CustomDomains: []CustomDomainInput{
			{Domain: "api.mycompany.com", ID: "dom-12345678"},
			{Domain: "edge.mycompany.com", ID: "dom-87654321", CFManaged: true},
		},
	}}

	routes := routesOf(t, input)
	if len(routes) != 3 {
		t.Fatalf("rendered %d IngressRoutes, want 3 (platform host and two custom domains)", len(routes))
	}
	want := traefikRouteMiddleware{Name: AppRateLimitMiddleware, Namespace: AppMiddlewareNamespace}
	for _, route := range routes {
		for _, r := range route.Spec.Routes {
			if len(r.Middlewares) != 1 || r.Middlewares[0] != want {
				t.Errorf("route %s (%s) has middlewares %+v, want only %+v", route.Metadata.Name, r.Match, r.Middlewares, want)
			}
		}
	}
	if AppRateLimitMiddleware != "rate-limit" || AppMiddlewareNamespace != "traefik" {
		t.Errorf("the routes reference %s/%s; the cells install traefik/rate-limit (infra/helm/traefik/middlewares.yaml)",
			AppMiddlewareNamespace, AppRateLimitMiddleware)
	}
}
