// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// The API replicas remember the nonces of signed service requests in the platform's Valkey,
// so a request used on one replica is refused by the others (loop-runtime#579).

import (
	"fmt"
	"strings"
	"testing"
)

func TestPreprodAPIRemembersNoncesInThePlatformValkey(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-api", "charts/loop-runtime-api", preprodOutputs...)
	for _, want := range []string{
		"name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR\n              value: \"master.loop-runtime-preprod.test.use1.cache.amazonaws.com:6379\"",
		"name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_PASSWORD\n              valueFrom:\n                secretKeyRef:\n                  name: loop-runtime-api-store\n                  key: token",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the preprod API lacks %q", want)
		}
	}
}

// Staging's nonces stay in the API's memory (#610), which protects only while it runs one replica.
func TestStagingAPIRemembersNoncesAloneWithOneReplica(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-api", "charts/loop-runtime-api", stagingOutputs...)
	for _, unwanted := range []string{"name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS", "service-auth-nonce-store-ca"} {
		if strings.Contains(rendered, unwanted) {
			t.Errorf("the staging API holds %q", unwanted)
		}
	}
	spec, _ := renderedObject(t, rendered, "Deployment", "loop-runtime-api")["spec"].(map[string]any)
	if fmt.Sprint(spec["replicas"]) != "1" {
		t.Errorf("the staging API runs %v replicas, want 1 while each remembers nonces alone", spec["replicas"])
	}
}

// Without a store the chart renders no address of its own, and one replica remembers alone.
func TestTheAPIChartNamesNoNonceStoreByDefault(t *testing.T) {
	out := renderChart(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", nil)
	for _, unwanted := range []string{"name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS", "service-auth-nonce-store-ca"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("the default render holds %q", unwanted)
		}
	}
}
