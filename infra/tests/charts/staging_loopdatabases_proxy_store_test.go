// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// On staging the database proxy shares its count of sessions per database (loop-runtime#354)
// through the platform's Valkey, the one the custom domain fleet keeps its certificates in.

import (
	"strings"
	"testing"
)

func TestStagingProxyCountsSessionsInThePlatformValkey(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loopdatabases-proxy", "infra/helm/loopdatabases-proxy", stagingOutputs...)
	deployment := renderedObject(t, rendered, "Deployment", "loopdatabases-proxy")
	if deployment == nil {
		t.Fatalf("staging renders no loopdatabases-proxy Deployment:\n%s", rendered)
	}
	for _, want := range []string{
		"name: LOOPDATABASES_PROXY_VALKEY_HOST\n              value: \"172.29.0.1\"",
		"name: LOOPDATABASES_PROXY_VALKEY_PORT\n              value: \"6379\"",
		"name: loopdatabases-proxy-store\n                  key: token",
		// The emulator's Valkey presents a certificate of the emulator's authority.
		"name: loopdatabases-proxy-emulator-ca",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the staging proxy lacks %q", want)
		}
	}
}

func TestStagingGivesTheProxyTheStoreToken(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "aws-secrets-manager", "infra/helm/aws-secrets-manager", stagingOutputs...)
	// The tenant database releases are not ordered before this one, so it brings the
	// namespace it writes into, and keeps it on uninstall.
	namespace := renderedObject(t, rendered, "Namespace", "loop-runtime-tenant-databases")
	if namespace == nil || dig(namespace, "metadata", "annotations", "helm.sh/resource-policy") != "keep" {
		t.Errorf("aws-secrets-manager does not create and keep loop-runtime-tenant-databases: %v", namespace)
	}
	secret := renderedObject(t, rendered, "ExternalSecret", "loopdatabases-proxy-store")
	if secret == nil {
		t.Fatal("no ExternalSecret loopdatabases-proxy-store")
	}
	if got := dig(secret, "metadata", "namespace"); got != "loop-runtime-tenant-databases" {
		t.Errorf("loopdatabases-proxy-store is in %v, want the proxy's namespace", got)
	}
	data, _ := dig(secret, "spec", "data").([]any)
	if len(data) != 1 {
		t.Fatalf("loopdatabases-proxy-store reads %d keys, want the token alone", len(data))
	}
	entry, _ := data[0].(map[string]any)
	if entry["secretKey"] != "token" || dig(entry, "remoteRef", "key") != "arn:aws:secretsmanager:us-east-1:000000000000:secret:loop-runtime-staging/valkey-auth-token-test" {
		t.Errorf("loopdatabases-proxy-store does not read the Valkey AUTH token: %v", entry)
	}
}
