// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// The aws-secrets-manager release writes the ghcr-pull ExternalSecret into
// loop-runtime-data-plane, and the data-plane releases that create that namespace need
// aws-secrets-manager first. On a cluster built from nothing the namespace did not exist
// yet, and the nightly rebuild failed with `namespaces "loop-runtime-data-plane" not
// found` (#435). The release renders the namespaces it writes into, and keeps them, so
// uninstalling it never deletes the services that run there.
func TestStagingPullSecretReleaseCreatesTheNamespacesItWritesInto(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "aws-secrets-manager", "infra/helm/aws-secrets-manager", stagingOutputs...)
	for _, namespace := range []string{"loop-runtime-system", "loop-runtime-data-plane"} {
		if renderedObject(t, rendered, "ExternalSecret", "ghcr-pull") == nil {
			t.Fatal("the staging aws-secrets-manager release renders no ghcr-pull ExternalSecret")
		}
		object := renderedObject(t, rendered, "Namespace", namespace)
		if object == nil {
			t.Errorf("the release writes ghcr-pull into %s but does not create the namespace: a fresh cluster fails before the data plane exists", namespace)
			continue
		}
		if got := dig(object, "metadata", "annotations", "helm.sh/resource-policy"); got != "keep" {
			t.Errorf("namespace %s has helm.sh/resource-policy %v, want keep: removing the release would delete the services in it", namespace, got)
		}
	}
}
