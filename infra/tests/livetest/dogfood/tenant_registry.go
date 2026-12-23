// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
)

// TenantRepositoryPrefixEnv names the prefix of the tenant image repositories in the
// environment's registry: tenantRegistry.repositoryPrefix of its helmfile values.
const TenantRepositoryPrefixEnv = "LOOP_RUNTIME_DOGFOOD_TENANT_REPOSITORY_PREFIX"

// The index types BuildKit pushes. ECR returns a manifest from BatchGetImage only to a
// caller that accepts its media type, and its default types are Docker schema types.
var indexMediaTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
}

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

// NewRegistryReader reads the registry with the AWS credentials of the run: on staging the
// emulator's, which kube_env exports, and on preprod the caller's.
func NewRegistryReader(ctx context.Context) (RegistryReader, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load the AWS configuration of the run: %w", err)
	}
	return ecr.NewFromConfig(cfg), nil
}

// RepositoryOfImage returns the repository of a digest reference
// (<registry host>/<repository>@<digest>), which the build names for each app.
func RepositoryOfImage(image string) (string, error) {
	name, digest, ok := strings.Cut(image, "@")
	host, repository, hasPath := strings.Cut(name, "/")
	if !ok || !strings.HasPrefix(digest, "sha256:") || !hasPath || host == "" || repository == "" {
		return "", fmt.Errorf("image %q is not <registry host>/<repository>@sha256:<digest>", image)
	}
	return repository, nil
}

// ListRepository returns every manifest of repo, by digest, with its tags sorted.
func ListRepository(ctx context.Context, api RegistryReader, repo string) (map[string]RepositoryImage, error) {
	images := map[string]RepositoryImage{}
	in := &ecr.DescribeImagesInput{RepositoryName: aws.String(repo)}
	for {
		out, err := api.DescribeImages(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("list the images of %s: %w", repo, err)
		}
		for _, d := range out.ImageDetails {
			digest := aws.ToString(d.ImageDigest)
			tags := slices.Clone(d.ImageTags)
			slices.Sort(tags)
			images[digest] = RepositoryImage{Digest: digest, Tags: tags, MediaType: aws.ToString(d.ImageManifestMediaType)}
		}
		if aws.ToString(out.NextToken) == "" {
			return images, nil
		}
		in.NextToken = out.NextToken
	}
}

// IndexManifests returns the digests the image index at digest lists, read back from the
// registry. A digest the registry does not return as an index is an error.
func IndexManifests(ctx context.Context, api RegistryReader, repo, digest string) ([]string, error) {
	out, err := api.BatchGetImage(ctx, &ecr.BatchGetImageInput{
		RepositoryName:     aws.String(repo),
		ImageIds:           []ecrtypes.ImageIdentifier{{ImageDigest: aws.String(digest)}},
		AcceptedMediaTypes: indexMediaTypes,
	})
	if err != nil {
		return nil, fmt.Errorf("read the index %s of %s: %w", digest, repo, err)
	}
	if len(out.Images) != 1 {
		var failures []string
		for _, f := range out.Failures {
			failures = append(failures, fmt.Sprintf("%s: %s", f.FailureCode, aws.ToString(f.FailureReason)))
		}
		return nil, fmt.Errorf("%s did not return %s as an index (%d images; failures %v)", repo, digest, len(out.Images), failures)
	}
	var index struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal([]byte(aws.ToString(out.Images[0].ImageManifest)), &index); err != nil {
		return nil, fmt.Errorf("parse the index %s of %s: %w", digest, repo, err)
	}
	digests := make([]string, 0, len(index.Manifests))
	for _, m := range index.Manifests {
		digests = append(digests, m.Digest)
	}
	return digests, nil
}

// SignatureTags are the tags cosign v2 gives the signature and the attestation of digest:
// sha256:<hex> becomes sha256-<hex>.sig and sha256-<hex>.att.
func SignatureTags(digest string) []string {
	base := strings.Replace(digest, ":", "-", 1)
	return []string{base + ".sig", base + ".att"}
}

// ImageWithTag returns the image of images tagged tag.
func ImageWithTag(images map[string]RepositoryImage, tag string) (RepositoryImage, bool) {
	for _, image := range images {
		if slices.Contains(image.Tags, tag) {
			return image, true
		}
	}
	return RepositoryImage{}, false
}

// RepositoryChanges says what after holds that before did not, and what before held that
// after lost: a manifest as its digest, a tag as "<digest> tagged <tag>". Both are sorted.
func RepositoryChanges(before, after map[string]RepositoryImage) (added, lost []string) {
	return missingFrom(before, after), missingFrom(after, before)
}

// IsBuildCache reports whether image is the build cache a build exported (naming.BuildCacheTag).
func IsBuildCache(image RepositoryImage) bool {
	return slices.Contains(image.Tags, naming.BuildCacheTag)
}

// RepositoryChangesApartFromCache is RepositoryChanges without the build cache. Every build
// exports its cache to the buildcache tag, a refused one too, so a cache manifest that is
// new in after and carries no other tag is not an addition, and the tag moving off the old
// one is not a loss. Any other tag, on a cache manifest too, still shows.
func RepositoryChangesApartFromCache(before, after map[string]RepositoryImage) (added, lost []string) {
	withoutCacheTag := func(images map[string]RepositoryImage, dropNewCache bool) map[string]RepositoryImage {
		out := make(map[string]RepositoryImage, len(images))
		for digest, image := range images {
			cache := IsBuildCache(image)
			image.Tags = slices.DeleteFunc(slices.Clone(image.Tags), func(tag string) bool { return tag == naming.BuildCacheTag })
			if _, old := before[digest]; dropNewCache && !old && cache && len(image.Tags) == 0 {
				continue
			}
			out[digest] = image
		}
		return out
	}
	return RepositoryChanges(withoutCacheTag(before, false), withoutCacheTag(after, true))
}

// missingFrom lists the manifests and tags of has that from does not hold.
func missingFrom(from, has map[string]RepositoryImage) []string {
	var missing []string
	for digest, image := range has {
		held, ok := from[digest]
		if !ok {
			missing = append(missing, digest)
		}
		for _, tag := range image.Tags {
			if !ok || !slices.Contains(held.Tags, tag) {
				missing = append(missing, digest+" tagged "+tag)
			}
		}
	}
	slices.Sort(missing)
	return missing
}
