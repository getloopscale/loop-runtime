// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"slices"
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

// Every public route of an app, its platform host and each custom domain, caps the request
// body with the app's own body-limit middleware (#678), rendered beside the route with the
// tenant plan's cap. Nothing else: no middleware that sets headers (the per-request CSP nonce
// of #59), and no Middleware of another namespace, which the cells' Traefik is to stop
// following (#1324). The rate limit per client (#677) is the cell's websecure entry point's, in front of
// every route, so it is not a route Middleware.
func TestAppRoutesAreRateLimitedAndBodyLimited(t *testing.T) {
	input := baseInput()
	input.AppRequestBodyLimit = 32 << 20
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
	ns := routes[0].Metadata.Namespace
	want := []traefikRouteMiddleware{
		{Name: "webapp-api-body-limit", Namespace: ns},
		{Name: "webapp-api-retry", Namespace: ns},
	}
	for _, route := range routes {
		for _, r := range route.Spec.Routes {
			if !slices.Equal(r.Middlewares, want) {
				t.Errorf("route %s (%s) has middlewares %+v, want %+v", route.Metadata.Name, r.Match, r.Middlewares, want)
			}
		}
	}

	mw := bodyLimitOf(t, input, "webapp-api-body-limit")
	if mw.Metadata.Namespace != ns {
		t.Errorf("the body limit is in namespace %q, want the routes' %q", mw.Metadata.Namespace, ns)
	}
	b := mw.Spec.Buffering
	if b.MaxRequestBodyBytes != 32<<20 {
		t.Errorf("maxRequestBodyBytes = %d, want the plan's %d", b.MaxRequestBodyBytes, 32<<20)
	}
	if !b.DisableResponseBuffer {
		t.Error("the body limit buffers the response: a streamed answer would reach the client only when it ends")
	}
	if b.DisableRequestBuffer {
		t.Error("the body limit streams the request: a body over the cap would be cut mid-way instead of refused with 413")
	}
	if b.MaxResponseBodyBytes != 0 {
		t.Errorf("maxResponseBodyBytes = %d; apps answer what they answer", b.MaxResponseBodyBytes)
	}
}

// A plan with no cap on the body gets no buffering middleware at all: buffering a request
// with no bound only adds a copy to the edge's disk. Its routes reference the retry alone.
func TestAppRoutesOfAPlanWithoutABodyCapHaveOnlyTheRetry(t *testing.T) {
	input := baseInput()
	input.AppRequestBodyLimit = NoRequestBodyLimit
	input.Apps = []AppManifestInput{{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"}}

	for _, route := range routesOf(t, input) {
		want := []traefikRouteMiddleware{{Name: "webapp-api-retry", Namespace: route.Metadata.Namespace}}
		for _, r := range route.Spec.Routes {
			if !slices.Equal(r.Middlewares, want) {
				t.Errorf("route %s has middlewares %+v, want %+v", route.Metadata.Name, r.Middlewares, want)
			}
		}
	}
	docs, err := RenderDocs(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		if doc.Kind == "Middleware" && doc.Name != "webapp-api-retry" {
			t.Errorf("rendered Middleware %s for a plan without a body cap", doc.Name)
		}
	}
}

// A request Traefik balanced to a pod that just died (an eviction, an OOM kill, a lost node)
// is sent again to another pod of the app, as long as Traefik could not reach the dead one
// (#1838). Traefik's retry arms itself only around the proxy and disarms once the request
// headers are written upstream, so a request the app received is never sent twice. It comes
// after the body limit: the buffering Middleware reads the client's body once, and a retry in
// front of it would buffer that body again, empty, and send the app nothing. A route to the
// interceptor still ends with its route header Middleware, as the cell's admission requires.
func TestAppRoutesRetryARequestThatNeverReachedThePod(t *testing.T) {
	for _, zero := range []bool{false, true} {
		input := baseInput()
		input.AppRequestBodyLimit = 32 << 20
		app := AppManifestInput{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123",
			CustomDomains: []CustomDomainInput{{Domain: "api.mycompany.com", ID: "dom-12345678"}}}
		if zero {
			app.Autoscaling = &AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3}
		}
		input.Apps = []AppManifestInput{app}

		for _, route := range routesOf(t, input) {
			ns := route.Metadata.Namespace
			want := []traefikRouteMiddleware{{Name: "webapp-api-body-limit", Namespace: ns}, {Name: "webapp-api-retry", Namespace: ns}}
			if zero {
				want = append(want, traefikRouteMiddleware{Name: "webapp-api-route", Namespace: ns})
			}
			for _, r := range route.Spec.Routes {
				if !slices.Equal(r.Middlewares, want) {
					t.Errorf("scale to zero %v: route %s has middlewares %+v, want %+v", zero, route.Metadata.Name, r.Middlewares, want)
				}
			}
		}

		mw := retryOf(t, input, "webapp-api-retry")
		// Three attempts: two pods of three dead at once still leave the request one more.
		if mw.Spec.Retry.Attempts != 3 || mw.Spec.Retry.InitialInterval != "100ms" {
			t.Errorf("scale to zero %v: the retry is %+v, want 3 attempts from 100ms", zero, mw.Spec.Retry)
		}
	}
}

type retryMiddleware struct {
	Metadata k8sMetadata `json:"metadata"`
	Spec     struct {
		Retry struct {
			Attempts        int    `json:"attempts"`
			InitialInterval string `json:"initialInterval"`
		} `json:"retry"`
	} `json:"spec"`
}

func retryOf(t *testing.T, input RenderInput, name string) retryMiddleware {
	t.Helper()
	docs, err := RenderDocs(input)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, doc := range docs {
		if doc.Kind != "Middleware" || doc.Name != name {
			continue
		}
		var mw retryMiddleware
		if err := sigsyaml.Unmarshal([]byte(doc.YAML), &mw); err != nil {
			t.Fatalf("decode Middleware %s: %v", name, err)
		}
		return mw
	}
	t.Fatalf("no Middleware %s among the rendered documents", name)
	return retryMiddleware{}
}

// A caller that forgot the cap would render routes with no body limit at all. RenderDocs
// refuses instead, as it refuses a missing plan.
func TestRender_RefusesAnAppRouteWithoutABodyLimit(t *testing.T) {
	input := baseInput()
	input.AppRequestBodyLimit = 0
	input.Apps = []AppManifestInput{{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"}}
	if _, err := RenderDocs(input); err == nil {
		t.Fatal("RenderDocs rendered an app route without a body limit; resolve it with ResolveTenantPlan")
	}
}

type bufferingMiddleware struct {
	Kind     string      `json:"kind"`
	Metadata k8sMetadata `json:"metadata"`
	Spec     struct {
		Buffering struct {
			MaxRequestBodyBytes   int64 `json:"maxRequestBodyBytes"`
			MaxResponseBodyBytes  int64 `json:"maxResponseBodyBytes"`
			DisableResponseBuffer bool  `json:"disableResponseBuffer"`
			DisableRequestBuffer  bool  `json:"disableRequestBuffer"`
		} `json:"buffering"`
	} `json:"spec"`
}

func bodyLimitOf(t *testing.T, input RenderInput, name string) bufferingMiddleware {
	t.Helper()
	docs, err := RenderDocs(input)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, doc := range docs {
		if doc.Kind != "Middleware" || doc.Name != name {
			continue
		}
		var mw bufferingMiddleware
		if err := sigsyaml.Unmarshal([]byte(doc.YAML), &mw); err != nil {
			t.Fatalf("decode Middleware %s: %v", name, err)
		}
		return mw
	}
	t.Fatalf("no Middleware %s among the rendered documents", name)
	return bufferingMiddleware{}
}
