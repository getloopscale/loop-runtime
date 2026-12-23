// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"path/filepath"
	"testing"
)

// The aws-emulator-e2e workflow installs the API chart with these values and waits for the
// pod to be ready. The API refuses to start without LOOP_RUNTIME_CUSTOM_DOMAIN_TLS (#991)
// and the chart gives it no default, so the values have to choose one.
func TestTheAWSEmulatorValuesStartTheAPI(t *testing.T) {
	values := filepath.Join(repoRoot(t), "infra", "tests", "awsemulator", "testdata", "values.yaml")
	rendered := renderChart(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", map[string]string{
		"global.registry":  "registry.example.test",
		"image.repository": "loop-runtime-api",
		"image.tag":        "e2e",
	}, values)

	config := renderedObject(t, rendered, "ConfigMap", "loop-runtime-api")
	if got := dig(config, "data", "LOOP_RUNTIME_CUSTOM_DOMAIN_TLS"); got != "cell" && got != "edge" {
		t.Errorf("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS = %v, want cell or edge: the API refuses to start without it", got)
	}
}
