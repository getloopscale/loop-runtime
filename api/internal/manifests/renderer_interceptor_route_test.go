// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/naming"
	sigsyaml "sigs.k8s.io/yaml"
)

func scaleToZeroServer() AppManifestInput {
	return AppManifestInput{
		Name:     "api",
		Type:     "server",
		Port:     8080,
		ImageRef: "reg:5000/acme/webapp:abc123",
		Autoscaling: &AutoscalingConfig{
			MinReplicas: 0,
			MaxReplicas: 5,
			TargetCPU:   80,
		},
	}
}

func docsOfKind(t *testing.T, rendered, kind string) []string {
	t.Helper()
	var out []string
	for _, doc := range splitDocs(rendered) {
		var resource struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &resource); err != nil {
			continue
		}
		if resource.Kind == kind {
			out = append(out, doc)
		}
	}
	return out
}

func parseInterceptorRoute(t *testing.T, rendered string) kedaInterceptorRoute {
	t.Helper()
	docs := docsOfKind(t, rendered, "InterceptorRoute")
	if len(docs) != 1 {
		t.Fatalf("%d InterceptorRoutes rendered, want 1", len(docs))
	}
	var ir kedaInterceptorRoute
	if err := sigsyaml.Unmarshal([]byte(docs[0]), &ir); err != nil {
		t.Fatalf("parse InterceptorRoute: %v", err)
	}
	return ir
}

// keda-add-ons-http 0.16 replaces HTTPScaledObject (v1alpha1, removed on its main branch) with InterceptorRoute
// (v1beta1). A server that scales to zero gets an InterceptorRoute: the interceptor sends the
// requests that carry the route's header to its Service and counts them for the HTTP trigger of
// the canonical ScaledObject. The add-on creates no ScaledObject for it.
func TestScaleToZeroServerRendersAnInterceptorRoute(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{scaleToZeroServer()}

	result := mustRender(t, input)

	if n := len(docsOfKind(t, result, "HTTPScaledObject")); n != 0 {
		t.Fatalf("%d HTTPScaledObjects rendered, want none", n)
	}
	ir := parseInterceptorRoute(t, result)
	if ir.APIVersion != "http.keda.sh/v1beta1" {
		t.Errorf("apiVersion %q, want http.keda.sh/v1beta1", ir.APIVersion)
	}
	if ir.Metadata.Name != InterceptorRouteName("webapp", "api") || ir.Metadata.Name != "webapp-api" {
		t.Errorf("name %q, want webapp-api", ir.Metadata.Name)
	}
	if ir.Spec.Target.Service != "webapp-api" || ir.Spec.Target.Port != 8080 {
		t.Errorf("target %+v, want service webapp-api port 8080", ir.Spec.Target)
	}
	wantRoute := ir.Metadata.Namespace + "/webapp-api"
	if len(ir.Spec.Rules) != 1 {
		t.Fatalf("rules %+v, want one", ir.Spec.Rules)
	}
	rule := ir.Spec.Rules[0]
	if len(rule.Hosts) != 0 || len(rule.Paths) != 0 {
		t.Errorf("rule %+v matches hosts or paths; it matches the route header alone", rule)
	}
	if len(rule.Headers) != 1 || rule.Headers[0].Name != RouteHeader || rule.Headers[0].Value == nil || *rule.Headers[0].Value != wantRoute {
		t.Errorf("rule headers %+v, want %s: %s", rule.Headers, RouteHeader, wantRoute)
	}
	if c := ir.Spec.ScalingMetric.Concurrency; c == nil || c.TargetValue != interceptorConcurrencyTarget {
		t.Errorf("scalingMetric %+v, want concurrency %d", ir.Spec.ScalingMetric, interceptorConcurrencyTarget)
	}
	cs := ir.Spec.ColdStart
	if cs == nil || cs.MaxPendingRequests == nil || *cs.MaxPendingRequests != interceptorMaxPendingRequests || cs.Overflow != "Reject" {
		t.Errorf("coldStart %+v, want maxPendingRequests %d with overflow Reject", cs, interceptorMaxPendingRequests)
	}
}

// The health path answers from the interceptor while the app is at zero, so a health check
// from outside does not wake it; with a ready replica the request reaches the app.
func TestInterceptorRouteServesTheHealthPathWithoutWakingTheApp(t *testing.T) {
	input := baseInput()
	app := scaleToZeroServer()
	app.HealthPath = "/ready"
	input.Apps = []AppManifestInput{app}

	ir := parseInterceptorRoute(t, mustRender(t, input))

	if len(ir.Spec.StaticRoutes) != 1 {
		t.Fatalf("staticRoutes %+v, want one for the health path", ir.Spec.StaticRoutes)
	}
	sr := ir.Spec.StaticRoutes[0]
	if len(sr.Rules) != 1 || len(sr.Rules[0].Paths) != 1 || sr.Rules[0].Paths[0].Value != "/ready" {
		t.Errorf("static route rules %+v, want path /ready", sr.Rules)
	}
	if sr.ResponseMode != "WhenUnavailable" || sr.Response.StatusCode != 200 {
		t.Errorf("static route %+v, want 200 only when unavailable", sr)
	}
}

// The interceptor matches a static route's path against the request's path alone, as a prefix
// by segment, and "/" matches every path (keda-add-ons-http 0.16.1, pkg/routing/match.go,
// MatchAnyPath). A health path with a query matches by its path; a health path of "/" gets no
// static route, or the app would answer 200 from the route for every request and never wake.
func TestInterceptorRouteHealthPathIsTheRequestPath(t *testing.T) {
	for _, c := range []struct {
		health string
		want   []string // the static route's paths; none when nil
	}{
		{health: "/api/ping?deep=1", want: []string{"/api/ping"}},
		{health: "/", want: nil},
		{health: "/?probe=1", want: nil},
	} {
		input := baseInput()
		app := scaleToZeroServer()
		app.HealthPath = c.health
		input.Apps = []AppManifestInput{app}
		ir := parseInterceptorRoute(t, mustRender(t, input))
		var got []string
		for _, sr := range ir.Spec.StaticRoutes {
			for _, r := range sr.Rules {
				for _, p := range r.Paths {
					got = append(got, p.Value)
				}
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("health path %q: static route paths %v, want %v", c.health, got, c.want)
		}
	}
}

// Every route of an app that scales to zero, its generated host and each custom domain, goes to
// the interceptor through the app's route Middleware, which writes the route header over any
// value the client sent. The interceptor then picks the app by that header, whatever the host.
func TestEveryRouteOfAnAppAtZeroWritesItsRouteHeader(t *testing.T) {
	input := baseInput()
	app := scaleToZeroServer()
	app.CustomDomains = []CustomDomainInput{
		{Domain: "api.mycompany.com", ID: "dom-1", CFManaged: true},
		{Domain: "shop.mycompany.com", ID: "dom-2", CFManaged: true},
	}
	input.Apps = []AppManifestInput{app}

	rendered := mustRender(t, input)
	ir := parseInterceptorRoute(t, rendered)
	wantRoute := ir.Metadata.Namespace + "/" + ir.Metadata.Name

	var middleware *traefikMiddleware
	for _, doc := range docsOfKind(t, rendered, "Middleware") {
		var mw traefikMiddleware
		if err := sigsyaml.Unmarshal([]byte(doc), &mw); err != nil {
			t.Fatalf("parse Middleware: %v", err)
		}
		if mw.Metadata.Name == routeHeaderMiddlewareName("webapp-api") {
			middleware = &mw
		}
	}
	if middleware == nil {
		t.Fatalf("no Middleware %s rendered", routeHeaderMiddlewareName("webapp-api"))
	}
	if middleware.Metadata.Namespace != ir.Metadata.Namespace || middleware.Spec.Headers == nil ||
		middleware.Spec.Headers.CustomRequestHeaders[RouteHeader] != wantRoute || len(middleware.Spec.Headers.CustomRequestHeaders) != 1 {
		t.Fatalf("Middleware %+v, want only %s: %s in %s", middleware, RouteHeader, wantRoute, ir.Metadata.Namespace)
	}

	routed := map[string]bool{}
	for _, doc := range docsOfKind(t, rendered, "IngressRoute") {
		var route traefikIngressRoute
		if err := sigsyaml.Unmarshal([]byte(doc), &route); err != nil {
			t.Fatalf("parse IngressRoute: %v", err)
		}
		for _, r := range route.Spec.Routes {
			if len(r.Services) != 1 || r.Services[0] != (traefikRouteService{Name: InterceptorService, Port: InterceptorPort}) {
				t.Errorf("route %q goes to %+v, want the interceptor", r.Match, r.Services)
				continue
			}
			last := r.Middlewares[len(r.Middlewares)-1]
			if last.Name != middleware.Metadata.Name || (last.Namespace != "" && last.Namespace != ir.Metadata.Namespace) {
				t.Errorf("route %q does not end with the route Middleware: %+v", r.Match, r.Middlewares)
			}
			routed[r.Match] = true
		}
	}
	for _, host := range []string{naming.AppHostname("acme", "webapp", "api", "production", "getloopscale.app.com"), "api.mycompany.com", "shop.mycompany.com"} {
		if !routed["Host(`"+host+"`)"] {
			t.Errorf("no route for %s to the interceptor; routed %v", host, routed)
		}
	}
}

// The route of an app at zero reaches the interceptor through an ExternalName Service of its
// own namespace, since the cells' Traefik is to stop following references across namespaces
// (#1324). The
// render writes that Service once for the environment, only when an app scales to zero.
func TestTheInterceptorIsReachedThroughAServiceOfTheEnvironment(t *testing.T) {
	input := baseInput()
	second := scaleToZeroServer()
	second.Name = "web"
	input.Apps = []AppManifestInput{scaleToZeroServer(), second}

	rendered := mustRender(t, input)
	ns := routesOf(t, input)[0].Metadata.Namespace
	var found []k8sExternalNameService
	for _, doc := range docsOfKind(t, rendered, "Service") {
		var svc k8sExternalNameService
		if err := sigsyaml.Unmarshal([]byte(doc), &svc); err != nil {
			t.Fatalf("parse Service: %v", err)
		}
		if svc.Metadata.Name == InterceptorService {
			found = append(found, svc)
		}
	}
	if len(found) != 1 {
		t.Fatalf("rendered %d Services named %s for two apps at zero, want 1", len(found), InterceptorService)
	}
	svc := found[0]
	if svc.Metadata.Namespace != ns || svc.Spec.Type != "ExternalName" ||
		svc.Spec.ExternalName != "keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local" ||
		len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8080 {
		t.Fatalf("Service %+v, want an ExternalName to the interceptor on 8080 in %s", svc, ns)
	}

	input.Apps = []AppManifestInput{{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"}}
	for _, doc := range docsOfKind(t, mustRender(t, input), "Service") {
		if strings.Contains(doc, "ExternalName") {
			t.Errorf("rendered an ExternalName Service for an environment with no app at zero:\n%s", doc)
		}
	}
}

// An app with any number of custom domains keeps one rule with one header.
func TestInterceptorRouteDoesNotGrowWithTheCustomDomains(t *testing.T) {
	input := baseInput()
	app := scaleToZeroServer()
	for i := range 300 {
		app.CustomDomains = append(app.CustomDomains, CustomDomainInput{Domain: fmt.Sprintf("d%03d.mycompany.com", i), ID: fmt.Sprintf("dom-%d", i)})
	}
	input.Apps = []AppManifestInput{app}

	ir := parseInterceptorRoute(t, mustRender(t, input))

	if len(ir.Spec.Rules) != 1 || len(ir.Spec.Rules[0].Hosts) != 0 || len(ir.Spec.Rules[0].Headers) != 1 {
		t.Fatalf("rules %+v, want one rule with one header and no host", ir.Spec.Rules)
	}
}

// A server that does not scale to zero writes no route header: nothing reads it.
func TestMinOneServerHasNoRouteMiddleware(t *testing.T) {
	input := baseInput()
	app := scaleToZeroServer()
	app.Autoscaling.MinReplicas = 1
	input.Apps = []AppManifestInput{app}

	for _, doc := range docsOfKind(t, mustRender(t, input), "Middleware") {
		if strings.Contains(doc, RouteHeader) {
			t.Fatalf("a min-one server renders a Middleware with %s:\n%s", RouteHeader, doc)
		}
	}
}

// The canonical ScaledObject carries the HTTP trigger: external-push to the add-on's scaler,
// naming the InterceptorRoute whose requests it counts.
func TestScaleToZeroScaledObjectCarriesTheHTTPTrigger(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{scaleToZeroServer()}

	so := parseScaledObject(t, mustRender(t, input))

	var push *kedaTrigger
	for i := range so.Spec.Triggers {
		if so.Spec.Triggers[i].Type == "external-push" {
			push = &so.Spec.Triggers[i]
		}
	}
	if push == nil {
		t.Fatalf("triggers %+v, want an external-push trigger", so.Spec.Triggers)
	}
	if push.Metadata["interceptorRoute"] != "webapp-api" || push.Metadata["scalerAddress"] != "keda-add-ons-http-external-scaler.keda:9090" {
		t.Errorf("external-push metadata %v, want interceptorRoute webapp-api and the add-on scaler", push.Metadata)
	}
}

// A server that keeps a replica has no InterceptorRoute and no HTTP trigger.
func TestMinOneServerHasNoInterceptorRoute(t *testing.T) {
	input := baseInput()
	app := scaleToZeroServer()
	app.Autoscaling.MinReplicas = 1
	input.Apps = []AppManifestInput{app}

	result := mustRender(t, input)

	if n := len(docsOfKind(t, result, "InterceptorRoute")); n != 0 {
		t.Errorf("%d InterceptorRoutes for a server with a minimum of 1, want none", n)
	}
	for _, tr := range parseScaledObject(t, result).Spec.Triggers {
		if tr.Type == "external-push" {
			t.Errorf("external-push trigger on a server with a minimum of 1")
		}
	}
}
