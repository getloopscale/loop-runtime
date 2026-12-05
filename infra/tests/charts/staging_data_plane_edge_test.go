// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// A customer's agent reaches loopguardrails, looprag, looptrace, loopskills and loopprompt on the
// app host, under /v1/trust, /v1/rag, /v1/lens, /v1/skills and /v1/promptly, with a console API key. Traefik asks loop-console's
// forward-auth for each call (getloopscale/loop-runtime#299): it answers with the tenant's key
// on the service in Authorization, or denies, and nothing reaches the service without that.
// /v1/memory stays loop-console's own API.
//
// loopprompt serves its API without a /v1 prefix (/prompts, /health), so /v1/promptly/x reaches
// it as /x; every other service is reached as /v1/x. Without the promptly route the service ran
// on staging and /v1/promptly/* answered 404, as if the product did not exist
// (getloopscale/loop-console#314).
var stagingDataPlaneEdge = []struct {
	prefix, service, authorizer string
	port                        int
	replacement                 string
}{
	{"trust", "loopguardrails", "forward-trust", 8080, "/v1/$1"},
	{"rag", "looprag", "forward-rag", 8787, "/v1/$1"},
	{"lens", "looptrace", "forward-lens", 4318, "/v1/$1"},
	{"skills", "loopskills", "forward-skills", 8080, "/v1/$1"},
	{"promptly", "loopprompt", "forward-promptly", 3000, "/$1"},
}

func renderStagingPublicRoutes(t *testing.T) string {
	t.Helper()
	return helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "public-routes",
		"infra/helm/public-routes", stagingOutputs...)
}

func dataPlaneEdgeRoute(t *testing.T, out, prefix string) map[string]any {
	t.Helper()
	ir := renderedObject(t, out, "IngressRoute", "public-data-plane")
	if ir == nil {
		t.Fatal("public-routes renders no IngressRoute public-data-plane on staging")
	}
	if ns := dig(ir, "metadata", "namespace"); ns != "loop-runtime-data-plane" {
		t.Errorf("public-data-plane is in %v, want loop-runtime-data-plane, beside the services", ns)
	}
	routes, _ := dig(ir, "spec", "routes").([]any)
	for _, r := range routes {
		route := r.(map[string]any)
		if strings.Contains(route["match"].(string), "PathPrefix(`/v1/"+prefix+"/`)") {
			return route
		}
	}
	t.Fatalf("public-data-plane has no route for /v1/%s/", prefix)
	return nil
}

func TestStaging_EdgeRoutesEachDataPlaneAPIToItsService(t *testing.T) {
	out := renderStagingPublicRoutes(t)

	for _, tc := range stagingDataPlaneEdge {
		route := dataPlaneEdgeRoute(t, out, tc.prefix)
		if !strings.HasPrefix(route["match"].(string), "Host(`app.staging.getloopscale.com`)") {
			t.Errorf("/v1/%s matches %v, want the app host", tc.prefix, route["match"])
		}
		// Above the console's own /v1/ routes (200, and 250 for streams).
		if p, _ := route["priority"].(int); p <= 250 {
			t.Errorf("/v1/%s has priority %v, want above the console's 250", tc.prefix, route["priority"])
		}
		svc := route["services"].([]any)[0].(map[string]any)
		if svc["name"] != tc.service || svc["port"] != tc.port {
			t.Errorf("/v1/%s goes to %v:%v, want %s:%d", tc.prefix, svc["name"], svc["port"], tc.service, tc.port)
		}
	}
}

func TestStaging_EdgeAsksLoopConsoleBeforeEachDataPlaneCall(t *testing.T) {
	out := renderStagingPublicRoutes(t)

	for _, tc := range stagingDataPlaneEdge {
		route := dataPlaneEdgeRoute(t, out, tc.prefix)
		var names []string
		for _, m := range route["middlewares"].([]any) {
			names = append(names, m.(map[string]any)["name"].(string))
		}
		auth := "data-plane-" + tc.prefix + "-auth"
		strip := "data-plane-" + tc.prefix + "-path"
		ai, si := indexOf(names, auth), indexOf(names, strip)
		if ai < 0 || si < 0 || ai > si {
			t.Errorf("/v1/%s middlewares = %v, want %s before %s", tc.prefix, names, auth, strip)
			continue
		}

		mw := renderedObject(t, out, "Middleware", auth)
		if mw == nil {
			t.Errorf("no Middleware %s", auth)
			continue
		}
		want := "http://loop-console.loop-runtime-system.svc.cluster.local:13002/internal/authz/" + tc.authorizer
		if got := dig(mw, "spec", "forwardAuth", "address"); got != want {
			t.Errorf("%s asks %v, want %s", auth, got, want)
		}
		headers, _ := dig(mw, "spec", "forwardAuth", "authResponseHeaders").([]any)
		if len(headers) != 1 || headers[0] != "Authorization" {
			t.Errorf("%s copies %v from the answer, want Authorization alone", auth, headers)
		}
		if dig(mw, "spec", "forwardAuth", "trustForwardHeader") != false {
			t.Errorf("%s trusts X-Forwarded-* from the client", auth)
		}

		rw := renderedObject(t, out, "Middleware", strip)
		if rw == nil {
			t.Errorf("no Middleware %s", strip)
			continue
		}
		if got := dig(rw, "spec", "replacePathRegex", "regex"); got != "^/v1/"+tc.prefix+"/(.*)" {
			t.Errorf("%s regex = %v", strip, got)
		}
		if got := dig(rw, "spec", "replacePathRegex", "replacement"); got != tc.replacement {
			t.Errorf("%s replacement = %v", strip, got)
		}
	}
}

// loop-console serves /v1/memory itself (its SDK surface), so the edge leaves it alone.
func TestStaging_EdgeLeavesMemoryToLoopConsole(t *testing.T) {
	ir := renderedObject(t, renderStagingPublicRoutes(t), "IngressRoute", "public-data-plane")
	if ir == nil {
		t.Fatal("public-routes renders no IngressRoute public-data-plane on staging")
	}
	routes, _ := dig(ir, "spec", "routes").([]any)
	for _, r := range routes {
		if strings.Contains(r.(map[string]any)["match"].(string), "/v1/memory") {
			t.Errorf("public-data-plane routes /v1/memory: %v", r)
		}
	}
}

func indexOf(xs []string, x string) int {
	for i, v := range xs {
		if v == x {
			return i
		}
	}
	return -1
}
