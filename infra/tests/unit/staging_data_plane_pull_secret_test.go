// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Several data-plane images (loopprompt, looprag, loopstore) are private packages on GHCR.
// A build the forge registry does not hold reaches the nodes only from ghcr.io, with the
// `ghcr-pull` Secret of the pod's namespace. One release writes that Secret into
// loop-runtime-data-plane, the aws-secrets-manager release, and every data-plane release
// only names it: two releases rendering the same ExternalSecret fail on Helm's ownership
// check, which is how looprag's own copy kept loopprompt from pulling.

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const dataPlaneNamespace = "loop-runtime-data-plane"

// pullSecretNamespaces returns the namespaces the aws-secrets-manager release writes the
// ghcr-pull Secret into, from its `namespaces: [a, b]` line.
func pullSecretNamespaces(t *testing.T, release string) []string {
	t.Helper()
	_, after, found := strings.Cut(release, "namespaces: [")
	if !found {
		t.Fatal("the aws-secrets-manager release writes the ghcr-pull Secret into no namespace")
	}
	list, _, _ := strings.Cut(after, "]")
	var namespaces []string
	for _, namespace := range strings.Split(list, ",") {
		namespaces = append(namespaces, strings.TrimSpace(namespace))
	}
	return namespaces
}

func TestStagingDataPlaneHasExactlyOneOwnerOfTheGHCRPullSecret(t *testing.T) {
	core := readRepoFile(t, "infra", "helmfile", "core.helmfile.yaml.gotmpl")
	var owners []string
	for _, namespace := range pullSecretNamespaces(t, helmfileRelease(t, core, "aws-secrets-manager")) {
		if namespace == dataPlaneNamespace {
			owners = append(owners, "aws-secrets-manager")
		}
	}
	// A data-plane overlay that sets secretName under imagePull renders its own
	// ExternalSecret named after it.
	overlays, err := filepath.Glob(filepath.Join(repoRoot(), "infra", "helmfile", "values", "staging", "*.yaml.gotmpl"))
	if err != nil {
		t.Fatalf("list the staging overlays: %v", err)
	}
	for _, path := range overlays {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if strings.Contains(string(body), "imagePull:") && strings.Contains(string(body), "secretName: ghcr-pull") {
			owners = append(owners, strings.TrimSuffix(filepath.Base(path), ".yaml.gotmpl"))
		}
	}
	if len(owners) != 1 || owners[0] != "aws-secrets-manager" {
		t.Errorf("the ghcr-pull ExternalSecret of %s is rendered by %v; want only the aws-secrets-manager release", dataPlaneNamespace, owners)
	}
}

func TestStagingDataPlaneReleasesPullWithTheGHCRPullSecret(t *testing.T) {
	core := readRepoFile(t, "infra", "helmfile", "core.helmfile.yaml.gotmpl")
	start := strings.Index(core, "{{- $onPlatformPostgres := list ")
	if start < 0 {
		t.Fatal("the helmfile has no range over the data-plane services")
	}
	block := core[start:]
	block = block[:strings.Index(block, "{{- end }}\n\n")]
	if !strings.Contains(block, "\"loopprompt\"") {
		t.Fatal("loopprompt is no longer one of the data-plane releases the range renders")
	}
	if !strings.Contains(block, "imagePullSecrets:\n          - name: ghcr-pull") {
		t.Error("the data-plane releases do not name the ghcr-pull Secret: loopprompt cannot pull a build that is only on GHCR")
	}
	deployment := readRepoFile(t, "infra", "helm", "data-plane-service", "templates", "deployment.yaml")
	if !strings.Contains(deployment, "$.Values.imagePullSecrets") {
		t.Error("the data-plane-service Deployment ignores imagePullSecrets")
	}
	chartSecrets := readRepoFile(t, "infra", "helm", "data-plane-service", "templates", "externalsecret.yaml")
	if strings.Contains(chartSecrets, ".imagePull") {
		t.Error("the data-plane-service chart still writes a pull Secret of its own: a second release in the namespace would own ghcr-pull too")
	}
}

func TestStagingSecretsReleaseTakesTheDataPlanePullSecretOverFromLooprag(t *testing.T) {
	// The cluster that ran looprag's copy holds the ExternalSecret under looprag's
	// ownership. The aws-secrets-manager release adopts it, and its keep policy stops the
	// looprag upgrade that drops it from deleting the adopted object.
	release := helmfileRelease(t, readRepoFile(t, "infra", "helmfile", "core.helmfile.yaml.gotmpl"), "aws-secrets-manager")
	if !strings.Contains(release, "takeOwnership: true") {
		t.Error("the aws-secrets-manager release does not take ownership: its upgrade fails on the ghcr-pull ExternalSecret looprag created")
	}
	template := readRepoFile(t, "infra", "helm", "aws-secrets-manager", "templates", "image-pull-secret.yaml")
	if !strings.Contains(template, "helm.sh/resource-policy: keep") {
		t.Error("the ghcr-pull ExternalSecret has no keep policy: looprag's upgrade deletes it after aws-secrets-manager adopted it")
	}
}
