// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// The API replicas remember the nonces of signed service requests in the platform's Valkey,
// so a request used on one replica is refused by the others (loop-runtime#579).

import (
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

func TestStagingAPIRemembersNoncesInThePlatformValkey(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-api", "charts/loop-runtime-api", stagingOutputs...)
	for _, want := range []string{
		"name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR\n              value: \"172.29.0.1:6379\"",
		"name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE\n              value: /etc/loop-runtime/service-auth-nonce-store-ca/ca.pem",
		"mountPath: /etc/loop-runtime/service-auth-nonce-store-ca\n",
		// The emulator's Valkey presents a certificate of the emulator's authority.
		"- name: service-auth-nonce-store-ca\n          configMap:\n            name: loop-runtime-api-store-emulator-ca",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the staging API lacks %q", want)
		}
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
