// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// The API replicas count their rate limits in the platform's Valkey, so two replicas admit
// the configured budget in total and not once each (loop-runtime#430).

import (
	"strings"
	"testing"
)

func TestStagingAPICountsRateLimitsInThePlatformValkey(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-api", "charts/loop-runtime-api", stagingOutputs...)
	if renderedObject(t, rendered, "Deployment", "loop-runtime-api") == nil {
		t.Fatalf("staging renders no loop-runtime-api Deployment:\n%s", rendered)
	}
	for _, want := range []string{
		"name: LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR\n              value: \"172.29.0.1:6379\"",
		"name: LOOP_RUNTIME_RATE_LIMIT_STORE_TLS\n              value: \"true\"",
		"name: LOOP_RUNTIME_RATE_LIMIT_STORE_PASSWORD\n              valueFrom:\n                secretKeyRef:\n                  name: loop-runtime-api-store\n                  key: token",
		"name: LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE\n              value: /etc/loop-runtime/rate-limit-store-ca/ca.pem",
		// The emulator's Valkey presents a certificate of the emulator's authority.
		"name: loop-runtime-api-store-emulator-ca",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the staging API lacks %q", want)
		}
	}
}

func TestStagingGivesTheAPITheStoreToken(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "aws-secrets-manager", "infra/helm/aws-secrets-manager", stagingOutputs...)
	secret := renderedObject(t, rendered, "ExternalSecret", "loop-runtime-api-store")
	if secret == nil {
		t.Fatal("no ExternalSecret loop-runtime-api-store")
	}
	if got := dig(secret, "metadata", "namespace"); got != "loop-runtime-system" {
		t.Errorf("loop-runtime-api-store is in %v, want the API's namespace", got)
	}
	data, _ := dig(secret, "spec", "data").([]any)
	if len(data) != 1 {
		t.Fatalf("loop-runtime-api-store reads %d keys, want the token alone", len(data))
	}
	entry, _ := data[0].(map[string]any)
	if entry["secretKey"] != "token" || dig(entry, "remoteRef", "key") != "arn:aws:secretsmanager:us-east-1:000000000000:secret:loop-runtime-staging/valkey-auth-token-test" {
		t.Errorf("loop-runtime-api-store does not read the Valkey AUTH token: %v", entry)
	}
}

// Without a store the chart renders none of it, and each replica counts alone.
func TestTheAPIChartNamesNoRateLimitStoreByDefault(t *testing.T) {
	out := renderChart(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", nil)
	if strings.Contains(out, "LOOP_RUNTIME_RATE_LIMIT_STORE") || strings.Contains(out, "rate-limit-store-ca") {
		t.Error("the default render names a rate limit store")
	}
}
