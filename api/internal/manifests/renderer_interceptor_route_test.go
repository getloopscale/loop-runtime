// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"errors"
	"fmt"
	"strings"
	"testing"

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
// (v1beta1). A server that scales to zero gets an InterceptorRoute: the interceptor routes its
// hosts to its Service and counts the requests for the HTTP trigger of the canonical
// ScaledObject. The add-on creates no ScaledObject for it.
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
	wantHost := "acme-webapp-api-production.getloopscale.app.com"
	if len(ir.Spec.Rules) != 1 || len(ir.Spec.Rules[0].Hosts) != 1 || ir.Spec.Rules[0].Hosts[0] != wantHost {
		t.Errorf("rules %+v, want one rule for host %s", ir.Spec.Rules, wantHost)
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

func TestInterceptorRouteCarriesTheCustomDomains(t *testing.T) {
	input := baseInput()
	app := scaleToZeroServer()
	app.CustomDomains = []CustomDomainInput{{Domain: "api.mycompany.com", ID: "dom-1", CFManaged: true}}
	input.Apps = []AppManifestInput{app}

	ir := parseInterceptorRoute(t, mustRender(t, input))

	hosts := map[string]bool{}
	for _, h := range ir.Spec.Rules[0].Hosts {
		hosts[h] = true
	}
	if len(hosts) != 2 || !hosts["acme-webapp-api-production.getloopscale.app.com"] || !hosts["api.mycompany.com"] {
		t.Errorf("hosts %v, want the generated host and api.mycompany.com", ir.Spec.Rules[0].Hosts)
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

func customDomains(n int) []CustomDomainInput {
	out := make([]CustomDomainInput, n)
	for i := range out {
		out[i] = CustomDomainInput{Domain: fmt.Sprintf("d%03d.mycompany.com", i), ID: fmt.Sprintf("dom-%d", i)}
	}
	return out
}

// The InterceptorRoute CRD of add-on 0.16.1 takes at most 16 hosts in a rule and 16 rules in a
// route. An app with more hosts than one rule holds gets them over several rules, each one full
// before the next starts, so every host still routes to the app.
func TestInterceptorRouteSpreadsManyHostsOverRulesOfSixteen(t *testing.T) {
	input := baseInput()
	app := scaleToZeroServer()
	app.CustomDomains = customDomains(40)
	input.Apps = []AppManifestInput{app}

	ir := parseInterceptorRoute(t, mustRender(t, input))

	wantSizes := []int{16, 16, 9}
	if len(ir.Spec.Rules) != len(wantSizes) {
		t.Fatalf("%d rules, want %d", len(ir.Spec.Rules), len(wantSizes))
	}
	seen := map[string]bool{}
	for i, rule := range ir.Spec.Rules {
		if len(rule.Hosts) != wantSizes[i] {
			t.Errorf("rule %d has %d hosts, want %d", i, len(rule.Hosts), wantSizes[i])
		}
		if len(rule.Paths) != 0 {
			t.Errorf("rule %d matches paths %v; every path of a host routes to the app", i, rule.Paths)
		}
		for _, h := range rule.Hosts {
			seen[h] = true
		}
	}
	if len(seen) != 41 {
		t.Errorf("%d distinct hosts routed, want 41 (the app's own and 40 custom domains)", len(seen))
	}
}

// Sixteen hosts fill one rule exactly; the seventeenth opens a second one.
func TestInterceptorRouteOpensASecondRuleAtTheSeventeenthHost(t *testing.T) {
	for _, tc := range []struct {
		domains, rules int
	}{{15, 1}, {16, 2}} {
		input := baseInput()
		app := scaleToZeroServer()
		app.CustomDomains = customDomains(tc.domains)
		input.Apps = []AppManifestInput{app}

		ir := parseInterceptorRoute(t, mustRender(t, input))

		if len(ir.Spec.Rules) != tc.rules {
			t.Errorf("%d hosts: %d rules, want %d", tc.domains+1, len(ir.Spec.Rules), tc.rules)
		}
	}
}

// Past 256 hosts the route cannot hold them and the API server would refuse it, so the render
// fails and names the app and the count instead of writing a release the cell cannot apply.
func TestRenderRefusesMoreHostsThanAnInterceptorRouteHolds(t *testing.T) {
	input := baseInput()
	app := scaleToZeroServer()
	app.CustomDomains = customDomains(MaxCustomDomainsPerApp)
	input.Apps = []AppManifestInput{app}
	if _, err := Render(input); err != nil {
		t.Fatalf("256 hosts: %v, want a route that holds them", err)
	}

	app.CustomDomains = customDomains(MaxCustomDomainsPerApp + 1)
	input.Apps = []AppManifestInput{app}
	_, err := Render(input)
	if !errors.Is(err, ErrInterceptorRouteHostLimit) {
		t.Fatalf("257 hosts: error %v, want ErrInterceptorRouteHostLimit", err)
	}
	for _, want := range []string{`"api"`, "257 hosts", "256"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}
