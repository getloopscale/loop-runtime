// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// The database proxy runs the loopdatabases image, which is private on GHCR. On staging the
// nodes pull it with the ghcr-pull Secret, so that Secret has to exist in the proxy's
// namespace and the proxy has to name it. The aws-secrets-manager release already creates
// loop-runtime-tenant-databases for the proxy's Valkey credential, so the namespace must
// still be rendered once: two Namespace objects with one name fail the Helm install.
func TestStagingDatabaseProxyPullsItsPrivateImageWithTheRegistryCredential(t *testing.T) {
	const namespace = "loop-runtime-tenant-databases"
	secrets := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "aws-secrets-manager", "infra/helm/aws-secrets-manager", stagingOutputs...)

	written := false
	for _, object := range renderedObjectsOfKind(t, secrets, "ExternalSecret") {
		if dig(object, "metadata", "name") == "ghcr-pull" && dig(object, "metadata", "namespace") == namespace {
			written = true
		}
	}
	if !written {
		t.Errorf("the staging aws-secrets-manager release writes no ghcr-pull into %s, where the database proxy pulls its private image", namespace)
	}

	count := 0
	for _, object := range renderedObjectsOfKind(t, secrets, "Namespace") {
		if dig(object, "metadata", "name") == namespace {
			count++
		}
	}
	if count != 1 {
		t.Errorf("the release renders %d Namespace objects named %s, want 1", count, namespace)
	}

	proxy := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loopdatabases-proxy", "infra/helm/loopdatabases-proxy", stagingOutputs...)
	deployment := renderedObject(t, proxy, "Deployment", "loopdatabases-proxy")
	if deployment == nil {
		t.Fatal("the staging loopdatabases-proxy release renders no Deployment named loopdatabases-proxy")
	}
	if got := dig(deployment, "spec", "template", "spec", "imagePullSecrets", 0, "name"); got != "ghcr-pull" {
		t.Errorf("the database proxy's first imagePullSecret is %v, want ghcr-pull", got)
	}
}
