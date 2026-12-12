// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"testing"
)

// platformScopes are the scopes the platform MCP server checks on every tool call (#390).
var platformScopes = []string{"platform.read", "platform.write", "platform.delete"}

// An MCP client registers itself with the authorization server before the user signs in
// (RFC 7591), because no one can pre-register every client a user may connect (#391).
// Hydra accepts registrations once `oidc.dynamic_client_registration` is on, but its
// discovery documents only advertise `registration_endpoint` when
// `webfinger.oidc_discovery.client_registration_url` is set; without it clients never find
// the endpoint. Measured on oryd/hydra:v26.2.0 on 2026-12-09.
func TestEveryEnvironmentAdvertisesDynamicClientRegistration(t *testing.T) {
	for _, env := range declaredPlatformEnvironments(t) {
		t.Run(env, func(t *testing.T) {
			t.Parallel()
			values := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "ory-hydra", append(append([]string{}, helmfileCoreEnv...), "HYDRA_DSN=render-test")...)
			config := dig(values, "hydra", "config")

			if enabled, _ := dig(config, "oidc", "dynamic_client_registration", "enabled").(bool); !enabled {
				t.Errorf("%s: oidc.dynamic_client_registration.enabled = %v, want true", env, dig(config, "oidc", "dynamic_client_registration", "enabled"))
			}
			defaultScope := stringList(dig(config, "oidc", "dynamic_client_registration", "default_scope"))
			for _, want := range append([]string{"openid", "offline_access"}, platformScopes...) {
				if !slices.Contains(defaultScope, want) {
					t.Errorf("%s: dynamic_client_registration.default_scope = %v, missing %q", env, defaultScope, want)
				}
			}

			// Clients reach the endpoint from outside the cluster, so it lives on the public
			// base, which differs from the issuer where the issuer is in-cluster (drill).
			public, _ := dig(config, "urls", "self", "public").(string)
			if public == "" {
				t.Fatalf("%s: urls.self.public is empty", env)
			}
			wantURL := public + "oauth2/register"
			if got, _ := dig(config, "webfinger", "oidc_discovery", "client_registration_url").(string); got != wantURL {
				t.Errorf("%s: webfinger.oidc_discovery.client_registration_url = %q, want %q", env, got, wantURL)
			}
			supported := stringList(dig(config, "webfinger", "oidc_discovery", "supported_scope"))
			for _, want := range platformScopes {
				if !slices.Contains(supported, want) {
					t.Errorf("%s: webfinger.oidc_discovery.supported_scope = %v, missing %q", env, supported, want)
				}
			}
		})
	}
}

func stringList(node any) []string {
	raw, _ := node.([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
