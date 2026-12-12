// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// Consent grants an RFC 8707 resource as the token audience only when it is listed in
// CONSENT_ALLOWED_RESOURCES (getloopscale/loop-console#802). The platform MCP server
// (#390) is the resource a third-party client asks for, so staging lists its URL: without
// it every MCP client is rejected with access_denied.

func TestCloudChartLeavesConsentResourcesUnsetByDefault(t *testing.T) {
	rendered := renderChart(t, cloudChartDir(t), "loop-console", nil)
	config := renderedObject(t, rendered, "ConfigMap", "loop-console")
	if got, declared := dig(config, "data").(map[string]any)["CONSENT_ALLOWED_RESOURCES"]; declared {
		t.Errorf("CONSENT_ALLOWED_RESOURCES = %v, want it absent: no resource is granted by default", got)
	}
}

func TestStagingConsentGrantsThePlatformMCPResource(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console", "charts/loop-console", stagingOutputs...)
	config := renderedObject(t, rendered, "ConfigMap", "loop-console")
	if got := dig(config, "data", "CONSENT_ALLOWED_RESOURCES"); got != "https://mcp.staging.getloopscale.com/mcp" {
		t.Errorf("CONSENT_ALLOWED_RESOURCES = %v, want https://mcp.staging.getloopscale.com/mcp", got)
	}
}
