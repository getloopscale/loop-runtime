// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/service/ecr"
)

// TenantRepositoryPrefixEnv names the prefix of the tenant image repositories in the
// environment's registry: tenantRegistry.repositoryPrefix of its helmfile values.
const TenantRepositoryPrefixEnv = "LOOP_RUNTIME_DOGFOOD_TENANT_REPOSITORY_PREFIX"

// RegistryReader is the read-only part of the ECR API the journeys use.
type RegistryReader interface {
	DescribeImages(ctx context.Context, in *ecr.DescribeImagesInput, opts ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error)
	BatchGetImage(ctx context.Context, in *ecr.BatchGetImageInput, opts ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error)
}

// RepositoryImage is one manifest a repository holds.
type RepositoryImage struct {
	Digest    string
	Tags      []string
	MediaType string
}

var errNotImplemented = errors.New("not implemented")

// NewRegistryReader reads the registry with the AWS credentials of the run.
func NewRegistryReader(ctx context.Context) (RegistryReader, error) {
	return nil, errNotImplemented
}

// TenantRepository is the repository of an app's images.
func TenantRepository(prefix, tenantID, project, app string) string { return "" }

// ListRepository returns every manifest of repo, by digest.
func ListRepository(ctx context.Context, api RegistryReader, repo string) (map[string]RepositoryImage, error) {
	return nil, errNotImplemented
}

// IndexManifests returns the digests the image index at digest lists.
func IndexManifests(ctx context.Context, api RegistryReader, repo, digest string) ([]string, error) {
	return nil, errNotImplemented
}

// SignatureTags are the tags cosign gives the signature and the attestation of digest.
func SignatureTags(digest string) []string { return nil }

// ImageWithTag returns the image of images tagged tag.
func ImageWithTag(images map[string]RepositoryImage, tag string) (RepositoryImage, bool) {
	return RepositoryImage{}, false
}

// RepositoryChanges says what after holds that before did not, and what before held that
// after lost.
func RepositoryChanges(before, after map[string]RepositoryImage) (added, lost []string) {
	return nil, nil
}
