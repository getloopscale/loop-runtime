// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// Traefik, the API and the console count requests per client address. Each has to know the
// same proxies: one that a service does not know is taken for the client, and everybody
// behind it shares one limit (#416).
func TestTheAPIAndTheConsoleTrustTheProxiesTraefikTrusts(t *testing.T) {
	for env, c := range map[string]struct {
		outputs []string
		want    string
	}{
		// On staging Traefik's own peer is a node (the VPC) or a node's pod gateway.
		"staging": {stagingOutputs, "10.40.0.0/16,100.64.0.0/16"},
		"preprod": {preprodOutputs, "10.50.0.0/16"},
	} {
		t.Run(env, func(t *testing.T) {
			api := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "loop-runtime-api", "charts/loop-runtime-api", c.outputs...)
			if got := dig(configMapWith(t, api, "LOOP_RUNTIME_TRUSTED_PROXY_CIDRS"), "data", "LOOP_RUNTIME_TRUSTED_PROXY_CIDRS"); got != c.want {
				t.Errorf("the API trusts %v, want %s", got, c.want)
			}
			console := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "loop-console", "charts/loop-console", c.outputs...)
			if got := dig(configMapWith(t, console, "TRUSTED_PROXY_CIDRS"), "data", "TRUSTED_PROXY_CIDRS"); got != c.want {
				t.Errorf("the console trusts %v, want %s", got, c.want)
			}
		})
	}
}

func configMapWith(t *testing.T, rendered, key string) map[string]any {
	t.Helper()
	for _, object := range renderedObjectsOfKind(t, rendered, "ConfigMap") {
		if dig(object, "data", key) != nil {
			return object
		}
	}
	return nil
}
