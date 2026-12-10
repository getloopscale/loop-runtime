// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// The platform MCP server (#390) ships as a second binary of the loop-runtime-api image
// and runs as its own Deployment in loop-runtime-system, where the service-auth Secrets
// it signs its API calls with already live. agentgateway, in loop-runtime-mcp, sends it
// the requests whose token it accepted.
const loopRuntimeMCPValues = `
image:
  registry: registry.example.test
  tag: develop-abc1234
issuer: https://auth.example.test/
publicUrl: https://mcp.example.test
`

func TestTheMCPServerRunsTheAPIImagesMCPBinary(t *testing.T) {
	out := renderChart(t, uniqueChart(t, "loop-runtime-mcp"), "loop-runtime-mcp", nil, writeValues(t, loopRuntimeMCPValues))

	deploy := renderedObject(t, out, "Deployment", "loop-runtime-mcp")
	if deploy == nil {
		t.Fatal("no Deployment loop-runtime-mcp rendered")
	}
	containers, _ := dig(deploy, "spec", "template", "spec", "containers").([]any)
	if len(containers) != 1 {
		t.Fatalf("containers = %v", containers)
	}
	c := containers[0].(map[string]any)
	if c["image"] != "registry.example.test/loopruntime-api:develop-abc1234" {
		t.Errorf("image = %v, want the loop-runtime-api image", c["image"])
	}
	if cmd := stringList(c["command"]); len(cmd) != 1 || cmd[0] != "/loop-runtime-mcp" {
		t.Errorf("command = %v, want [/loop-runtime-mcp]", cmd)
	}

	env := map[string]map[string]any{}
	for _, item := range c["env"].([]any) {
		e := item.(map[string]any)
		env[e["name"].(string)] = e
	}
	for name, want := range map[string]string{
		"LOOP_RUNTIME_MCP_ISSUER":                "https://auth.example.test/",
		"LOOP_RUNTIME_MCP_RESOURCE":              "https://mcp.example.test/mcp",
		"LOOP_RUNTIME_MCP_RESOURCE_METADATA_URL": "https://mcp.example.test/.well-known/oauth-protected-resource/mcp",
		"LOOP_RUNTIME_MCP_JWKS_URL":              "http://ory-hydra-public.loop-runtime-auth.svc.cluster.local:4444/.well-known/jwks.json",
		"LOOP_RUNTIME_MCP_ENGINE_URL":            "http://loop-runtime-api.loop-runtime-system.svc.cluster.local:3001",
	} {
		if got := env[name]["value"]; got != want {
			t.Errorf("%s = %v, want %q", name, got, want)
		}
	}
	for name, secret := range map[string][2]string{
		"LOOP_RUNTIME_SERVICE_AUTH_SECRET":              {"loop-runtime-service-auth", "LOOP_RUNTIME_SERVICE_AUTH_SECRET"},
		// Its own key, not loop-console's (#399): the API trusts it for loop-runtime-mcp only.
		"LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY": {"loop-runtime-service-auth-mcp-ed25519", "private"},
	} {
		ref := dig(env[name], "valueFrom", "secretKeyRef")
		if dig(ref, "name") != secret[0] || dig(ref, "key") != secret[1] {
			t.Errorf("%s secretKeyRef = %v, want %s/%s", name, ref, secret[0], secret[1])
		}
	}
	if dig(c, "readinessProbe", "httpGet", "path") != "/healthz" {
		t.Errorf("readinessProbe = %v, want GET /healthz", dig(c, "readinessProbe"))
	}
	if dig(c, "securityContext", "readOnlyRootFilesystem") != true || dig(c, "securityContext", "allowPrivilegeEscalation") != false {
		t.Errorf("securityContext = %v", dig(c, "securityContext"))
	}

	svc := renderedObject(t, out, "Service", "loop-runtime-mcp")
	ports, _ := dig(svc, "spec", "ports").([]any)
	if len(ports) != 1 || dig(ports[0], "port") != 8080 {
		t.Errorf("service ports = %v, want 8080", ports)
	}
}

func TestTheMCPServerChartRefusesToRenderWithoutItsPublicURL(t *testing.T) {
	for _, drop := range []string{"publicUrl", "issuer", "tag"} {
		var kept []string
		for _, line := range strings.Split(loopRuntimeMCPValues, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), drop+":") {
				kept = append(kept, line)
			}
		}
		if _, err := renderChartE(t, uniqueChart(t, "loop-runtime-mcp"), "loop-runtime-mcp", nil, writeValues(t, strings.Join(kept, "\n"))); err == nil {
			t.Errorf("rendered without %s", drop)
		}
	}
}

func TestStagingServesThePlatformMCPServer(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-mcp", helmfileCoreEnv...)
	if got := dig(values, "publicUrl"); got != "https://mcp.staging.getloopscale.com" {
		t.Errorf("publicUrl = %v", got)
	}
	if got := dig(values, "issuer"); got != "https://auth.staging.getloopscale.com/" {
		t.Errorf("issuer = %v, want Hydra's issuer spelled as Hydra spells it", got)
	}
	if tag, _ := dig(values, "image", "tag").(string); !strings.HasPrefix(tag, "develop-") {
		t.Errorf("image.tag = %v, want the pinned loopruntime-api build", dig(values, "image", "tag"))
	}

	gateway := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "mcp-gateway", helmfileCoreEnv...)
	servers, _ := dig(gateway, "servers").([]any)
	var platform map[string]any
	for _, s := range servers {
		if dig(s, "name") == "platform" {
			platform = s.(map[string]any)
		}
	}
	if platform == nil {
		t.Fatalf("mcp-gateway servers = %v, want one named platform", servers)
	}
	for key, want := range map[string]any{
		"path":         "/mcp",
		"publicOrigin": "https://mcp.staging.getloopscale.com",
		"host":         "loop-runtime-mcp.loop-runtime-system.svc.cluster.local",
		"port":         8080,
		"upstreamPath": "/mcp",
	} {
		if platform[key] != want {
			t.Errorf("platform server %s = %v, want %v", key, platform[key], want)
		}
	}
}

// The sandbox tools reach LoopSandbox where loop-console's sandbox gateway does; without
// the URL the server runs without them.
func TestTheMCPServerGetsTheSandboxURLOnlyWhenSet(t *testing.T) {
	envOf := func(values string) map[string]any {
		out := renderChart(t, uniqueChart(t, "loop-runtime-mcp"), "loop-runtime-mcp", nil, writeValues(t, values))
		deploy := renderedObject(t, out, "Deployment", "loop-runtime-mcp")
		c := dig(deploy, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
		env := map[string]any{}
		for _, item := range c["env"].([]any) {
			e := item.(map[string]any)
			env[e["name"].(string)] = e["value"]
		}
		return env
	}
	if _, ok := envOf(loopRuntimeMCPValues)["LOOP_RUNTIME_MCP_SANDBOX_URL"]; ok {
		t.Error("LOOP_RUNTIME_MCP_SANDBOX_URL is set without sandboxUrl")
	}
	if got := envOf(loopRuntimeMCPValues + "sandboxUrl: http://10.40.0.1:8090\n")["LOOP_RUNTIME_MCP_SANDBOX_URL"]; got != "http://10.40.0.1:8090" {
		t.Errorf("LOOP_RUNTIME_MCP_SANDBOX_URL = %v", got)
	}
}
