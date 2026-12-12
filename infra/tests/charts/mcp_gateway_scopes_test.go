// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"strings"
	"testing"
)

// An MCP client picks the scopes it asks for from the server's protected-resource
// metadata, `scopes_supported` (RFC 9728), when the 401 names none; with neither it asks
// for no scope at all. Claude Code did that against staging on 2026-12-09: the token came
// back with an empty `scp`, and every tool of the platform server refused it (#390). A
// server that lists `scopes` publishes them.
func TestMCPGatewayPublishesTheScopesAServerChecks(t *testing.T) {
	rendered := renderMCPGateway(t, strings.Replace(mcpGatewayValues, "    upstreamPath: /mcp\n",
		"    upstreamPath: /mcp\n    scopes: [memory.read, memory.write]\n", 1))
	policy := renderedObject(t, rendered, "AgentgatewayPolicy", "mcp-memory")
	if policy == nil {
		t.Fatal("no AgentgatewayPolicy named mcp-memory rendered")
	}
	got := stringList(dig(policy, "spec", "traffic", "jwtAuthentication", "mcp", "resourceMetadata", "scopes_supported"))
	if !slices.Equal(got, []string{"memory.read", "memory.write"}) {
		t.Errorf("resourceMetadata.scopes_supported = %v, want [memory.read memory.write]", got)
	}
}

func TestMCPGatewayOmitsScopesAServerDoesNotDeclare(t *testing.T) {
	policy := renderedObject(t, renderMCPGateway(t, mcpGatewayValues), "AgentgatewayPolicy", "mcp-memory")
	if got := dig(policy, "spec", "traffic", "jwtAuthentication", "mcp", "resourceMetadata", "scopes_supported"); got != nil {
		t.Errorf("resourceMetadata.scopes_supported = %v, want it absent", got)
	}
}

func TestStagingPublishesThePlatformScopes(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "mcp-gateway", helmfileCoreEnv...)
	servers, _ := dig(values, "servers").([]any)
	for _, s := range servers {
		if dig(s, "name") != "platform" {
			continue
		}
		if got := stringList(dig(s, "scopes")); !slices.Equal(got, platformScopes) {
			t.Errorf("staging platform server scopes = %v, want %v", got, platformScopes)
		}
		return
	}
	t.Fatalf("no platform server in the staging mcp-gateway values: %v", servers)
}
