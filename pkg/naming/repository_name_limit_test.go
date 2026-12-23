// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package naming

import (
	"strings"
	"testing"
)

// The longest repository path every part of a build accepts, written out here rather than
// read from the code, so the test checks the code against its sources:
//   - ECR, CreateRepository API reference, request parameter repositoryName: "Length
//     Constraints: Minimum length of 2. Maximum length of 256."
//     https://docs.aws.amazon.com/AmazonECR/latest/APIReference/API_CreateRepository.html
//   - BuildKit v0.18.2 parses image and cache references with github.com/distribution/reference
//     v0.6.0, whose Parse refuses a path (the domain not counted) longer than
//     RepositoryNameTotalLengthMax = 255.
//     https://github.com/distribution/reference/blob/v0.6.0/reference.go
const ecrRepositoryNameMax = 255

const ecrHost = "123456789012.dkr.ecr.us-east-1.amazonaws.com"

// longestOwners are the longest tenant, project id and app the platform creates.
func longestOwners() (tenant string, project ProjectRef, app string) {
	return "tn-" + strings.Repeat("t", MaxTenantIDLength-len("tn-")),
		ProjectRef("proj-" + strings.Repeat("f", ProjectRefLength-len("proj-"))),
		"a" + strings.Repeat("b", MaxAppNameLength-1)
}

// The registry accepts the longest prefix only if the longest tenant, project id and app
// under it still make a repository name ECR accepts.
func TestTheLongestTenantRepositoryFitsECR(t *testing.T) {
	prefix := strings.Repeat("p", MaxTenantRepositoryPrefixLength-len("-tenants")) + "-tenants"
	registry, err := ParseTenantRegistry(ecrHost + "/" + prefix)
	if err != nil {
		t.Fatalf("the longest prefix (%d characters) was refused: %v", len(prefix), err)
	}
	tenant, project, app := longestOwners()

	image, err := registry.Image(tenant, project, app)

	if err != nil {
		t.Fatalf("the longest owners under the longest prefix were refused: %v", err)
	}
	if len(image.Repository) > ecrRepositoryNameMax {
		t.Errorf("repository name is %d characters, ECR accepts at most %d", len(image.Repository), ecrRepositoryNameMax)
	}
}

// A prefix one character longer would let a tenant with the longest owners make a name ECR
// refuses, at its first build: startup refuses it instead.
func TestParseTenantRegistryRefusesAPrefixTheLongestOwnersWouldOverflow(t *testing.T) {
	prefix := strings.Repeat("p", MaxTenantRepositoryPrefixLength+1-len("-tenants")) + "-tenants"
	tenant, project, app := longestOwners()
	if got := len(prefix + "/" + tenant + "/" + string(project) + "/" + app); got <= ecrRepositoryNameMax {
		t.Fatalf("the test's prefix gives a %d character name, not one over ECR's %d", got, ecrRepositoryNameMax)
	}

	if _, err := ParseTenantRegistry(ecrHost + "/" + prefix); err == nil {
		t.Errorf("a %d character prefix was accepted; with the longest owners it overflows ECR's %d", len(prefix), ecrRepositoryNameMax)
	}
}

// The bootstrap path names a tenant "tn-" and its sanitized slug: however long the slug a
// user types, the id stays within MaxTenantIDLength.
func TestABootstrappedTenantIDFitsTheBudget(t *testing.T) {
	if id := "tn-" + TenantSlug(strings.Repeat("slug", 40)); len(id) > MaxTenantIDLength {
		t.Errorf("tenant id %q is %d characters, more than MaxTenantIDLength (%d)", id, len(id), MaxTenantIDLength)
	}
}

// A tenant id is a Kubernetes label value on the build's Workflow and Secret, so it has at
// most 63 characters (https://kubernetes.io/docs/concepts/overview/working-with-objects/labels/).
func TestTheLongestTenantIDIsAKubernetesLabelValue(t *testing.T) {
	if MaxTenantIDLength > 63 {
		t.Errorf("MaxTenantIDLength is %d; a label value has at most 63 characters", MaxTenantIDLength)
	}
}

// A registry URL with a trailing slash is refused: the push and the release would name the
// repository differently, one with a double slash.
func TestParseTenantRegistryRefusesATrailingSlash(t *testing.T) {
	if _, err := ParseTenantRegistry(ecrHost + "/loop-runtime-tenants/"); err == nil {
		t.Error("a registry URL with a trailing slash was accepted")
	}
}
