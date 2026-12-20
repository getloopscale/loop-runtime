// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// The API refuses to start without LOOP_RUNTIME_CUSTOM_DOMAIN_TLS (#991). A default in the
// chart would hand it a value no environment chose and skip that refusal, so the chart
// passes the setting only when the install sets it.
func TestTheAPIChartGivesNoDefaultForWhereCustomDomainTLSEnds(t *testing.T) {
	chart := uniqueChart(t, "loop-runtime-api")

	config := renderedObject(t, renderChart(t, chart, "loop-runtime-api", nil), "ConfigMap", "loop-runtime-api")
	if got, set := dig(config, "data").(map[string]any)["LOOP_RUNTIME_CUSTOM_DOMAIN_TLS"]; set {
		t.Errorf("without config.customDomainTLS the chart sets LOOP_RUNTIME_CUSTOM_DOMAIN_TLS=%v; the API must refuse to start instead", got)
	}

	for _, mode := range []string{"cell", "edge"} {
		rendered := renderChart(t, chart, "loop-runtime-api", map[string]string{"config.customDomainTLS": mode})
		config := renderedObject(t, rendered, "ConfigMap", "loop-runtime-api")
		if got := dig(config, "data", "LOOP_RUNTIME_CUSTOM_DOMAIN_TLS"); got != mode {
			t.Errorf("config.customDomainTLS=%s: LOOP_RUNTIME_CUSTOM_DOMAIN_TLS = %v", mode, got)
		}
	}
}
