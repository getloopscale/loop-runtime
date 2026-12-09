// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// Hydra answers dynamic client registration with empty members (client_uri "",
// contacts null; ory/hydra#4050) that MCP clients such as Claude Code refuse. loop-console
// answers the registration in Hydra's place and drops them (getloopscale/loop-console#804).
// The edge keeps the address Hydra advertises and sends only the registration itself, a
// POST to exactly /oauth2/register, to the console, ahead of the Hydra route; reading,
// updating or deleting a registered client (/oauth2/register/<id>, RFC 7592) stays on Hydra.
func TestClientRegistrationOnTheAuthHostGoesToTheConsole(t *testing.T) {
	values := writeValues(t, `
identity:
  enabled: true
  host: auth.example.test
console:
  enabled: true
  host: app.example.test
`)
	out := renderChart(t, uniqueChart(t, "public-routes"), "public-routes", nil, values)

	var identity *renderedIngressRoute
	for _, ir := range ingressRoutesIn(t, out) {
		if ir.Metadata.Name == "public-identity" {
			identity = &ir
		}
	}
	if identity == nil {
		t.Fatal("no IngressRoute named public-identity rendered")
	}
	want := "Host(`auth.example.test`) && Method(`POST`) && Path(`/oauth2/register`)"
	var registration, hydra *renderedRoute
	for i, r := range identity.Spec.Routes {
		switch {
		case r.Match == want:
			registration = &identity.Spec.Routes[i]
		case strings.Contains(r.Match, "PathPrefix(`/oauth2/`)"):
			hydra = &identity.Spec.Routes[i]
		}
	}
	if registration == nil {
		t.Fatalf("no route matching %q in public-identity", want)
	}
	if len(registration.Services) != 1 || registration.Services[0].Name != "loop-console" {
		t.Errorf("registration services = %+v, want loop-console", registration.Services)
	}
	if hydra == nil || registration.Priority <= hydra.Priority {
		t.Errorf("registration priority %d must be above the Hydra route's (%+v)", registration.Priority, hydra)
	}
	if got := middlewareNames(*registration); len(got) == 0 {
		t.Error("the registration route has no middlewares; it must carry the same edge middlewares as Hydra's")
	}
}

// Without the console nothing answers in Hydra's place, so registration stays on Hydra.
func TestClientRegistrationStaysOnHydraWithoutTheConsole(t *testing.T) {
	values := writeValues(t, `
identity:
  enabled: true
  host: auth.example.test
`)
	out := renderChart(t, uniqueChart(t, "public-routes"), "public-routes", nil, values)
	if strings.Contains(out, "Path(`/oauth2/register`)") {
		t.Error("a registration route rendered with console.enabled unset")
	}
}
