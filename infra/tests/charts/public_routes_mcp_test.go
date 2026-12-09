// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"strings"
	"testing"
)

// The platform MCP server lives at its own host, https://mcp.<domain>/mcp (#390, #392).
// The edge passes that host to Traefik like every other public host, and Traefik sends
// all of it to the agentgateway Service, which checks the token and serves the discovery
// documents. MCP answers with Server-Sent Events, so the route skips the buffering
// body-limit middleware, which would hold the stream until it ends.
func TestTheMCPHostReachesTheGatewayUnbuffered(t *testing.T) {
	values := writeValues(t, `
mcp:
  enabled: true
  host: mcp.example.test
`)
	out := renderChart(t, uniqueChart(t, "public-routes"), "public-routes", nil, values)

	route := renderedObject(t, out, "IngressRoute", "public-mcp")
	if route == nil {
		t.Fatal("no IngressRoute named public-mcp rendered")
	}
	if ns := dig(route, "metadata", "namespace"); ns != "loop-runtime-mcp" {
		t.Errorf("namespace = %v, want loop-runtime-mcp, where agentgateway creates the Service", ns)
	}
	var mcp *renderedIngressRoute
	for i, ir := range ingressRoutesIn(t, out) {
		if ir.Metadata.Name == "public-mcp" {
			mcp = &ingressRoutesIn(t, out)[i]
		}
	}
	if mcp == nil || len(mcp.Spec.Routes) != 1 {
		t.Fatalf("want public-mcp with one route, got %+v", mcp)
	}
	r := mcp.Spec.Routes[0]
	if r.Match != "Host(`mcp.example.test`)" {
		t.Errorf("match = %q, want the whole host", r.Match)
	}
	if len(r.Services) != 1 || r.Services[0].Name != "mcp" {
		t.Errorf("services = %+v, want the gateway Service mcp", r.Services)
	}
	if got := middlewareNames(r); !slices.Equal(got, []string{"rate-limit"}) {
		t.Errorf("middlewares = %v, want [rate-limit]: body-limit buffers the SSE responses", got)
	}
}

func TestTheMCPHostIsOffByDefault(t *testing.T) {
	out := renderChart(t, uniqueChart(t, "public-routes"), "public-routes", nil, writeValues(t, "{}\n"))
	if strings.Contains(out, "public-mcp") {
		t.Error("public-mcp rendered with mcp.enabled unset")
	}
}

func TestStagingServesTheMCPHost(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "public-routes", helmfileCoreEnv...)
	if enabled, _ := dig(values, "mcp", "enabled").(bool); !enabled {
		t.Errorf("staging public-routes mcp.enabled = %v, want true", dig(values, "mcp", "enabled"))
	}
	if host := dig(values, "mcp", "host"); host != "mcp.staging.getloopscale.com" {
		t.Errorf("staging public-routes mcp.host = %v, want mcp.staging.getloopscale.com", host)
	}
}
