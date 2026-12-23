// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package imagecheck

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
)

const (
	ociIndex    = "application/vnd.oci.image.index.v1+json"
	ociManifest = "application/vnd.oci.image.manifest.v1+json"
)

// storedImage is one manifest a repository of the double holds: its media type, its body
// and the size ECR reports for it.
type storedImage struct {
	mediaType string
	body      string
	size      *int64
}

// registryDouble answers DescribeImages and BatchGetImage the way ECR does for the
// digests it holds: a missing digest is ImageNotFoundException from DescribeImages and a
// failure entry, not an error, from BatchGetImage.
type registryDouble struct {
	repo    string
	images  map[string]storedImage
	tags    map[string]string // tag -> digest, such as cosign's sha256-<hex>.sig
	err     error
	deleted []string
}

func (r *registryDouble) DescribeImages(_ context.Context, in *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	if r.err != nil {
		return nil, r.err
	}
	if aws.ToString(in.RepositoryName) != r.repo {
		return nil, &ecrtypes.RepositoryNotFoundException{Message: aws.String("no repository")}
	}
	var out ecr.DescribeImagesOutput
	for _, id := range in.ImageIds {
		digest := aws.ToString(id.ImageDigest)
		img, ok := r.images[digest]
		if !ok {
			return nil, &ecrtypes.ImageNotFoundException{Message: aws.String("not found")}
		}
		out.ImageDetails = append(out.ImageDetails, ecrtypes.ImageDetail{
			ImageDigest:            aws.String(digest),
			ImageManifestMediaType: aws.String(img.mediaType),
			ImageSizeInBytes:       img.size,
		})
	}
	return &out, nil
}

func (r *registryDouble) BatchGetImage(_ context.Context, in *ecr.BatchGetImageInput, _ ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
	if r.err != nil {
		return nil, r.err
	}
	var out ecr.BatchGetImageOutput
	for _, id := range in.ImageIds {
		digest := aws.ToString(id.ImageDigest)
		img, ok := r.images[digest]
		if !ok || aws.ToString(in.RepositoryName) != r.repo {
			out.Failures = append(out.Failures, ecrtypes.ImageFailure{
				ImageId: &ecrtypes.ImageIdentifier{ImageDigest: aws.String(digest)}, FailureCode: ecrtypes.ImageFailureCodeImageNotFound,
			})
			continue
		}
		out.Images = append(out.Images, ecrtypes.Image{
			ImageId:                &ecrtypes.ImageIdentifier{ImageDigest: aws.String(digest)},
			ImageManifest:          aws.String(img.body),
			ImageManifestMediaType: aws.String(img.mediaType),
		})
	}
	return &out, nil
}

// BatchDeleteImage deletes as ECR does: a digest it does not hold is an ImageNotFound
// failure, and a manifest an index it still holds names is refused with
// ImageReferencedByManifestList, so the index has to go first.
func (r *registryDouble) BatchDeleteImage(_ context.Context, in *ecr.BatchDeleteImageInput, _ ...func(*ecr.Options)) (*ecr.BatchDeleteImageOutput, error) {
	if r.err != nil {
		return nil, r.err
	}
	var out ecr.BatchDeleteImageOutput
	for _, id := range in.ImageIds {
		digest := aws.ToString(id.ImageDigest)
		if tag := aws.ToString(id.ImageTag); tag != "" {
			digest = r.tags[tag]
			delete(r.tags, tag)
		}
		failure := func(code ecrtypes.ImageFailureCode) {
			out.Failures = append(out.Failures, ecrtypes.ImageFailure{ImageId: &id, FailureCode: code})
		}
		if _, ok := r.images[digest]; !ok || aws.ToString(in.RepositoryName) != r.repo {
			failure(ecrtypes.ImageFailureCodeImageNotFound)
			continue
		}
		if r.referenced(digest) {
			failure(ecrtypes.ImageFailureCodeImageReferencedByManifestList)
			continue
		}
		delete(r.images, digest)
		for tag, tagged := range r.tags {
			if tagged == digest {
				delete(r.tags, tag)
			}
		}
		r.deleted = append(r.deleted, digest)
		out.ImageIds = append(out.ImageIds, id)
	}
	return &out, nil
}

// referenced reports whether an index the double still holds names digest.
func (r *registryDouble) referenced(digest string) bool {
	for _, img := range r.images {
		if img.body == "" {
			continue
		}
		var index imageIndex
		if json.Unmarshal([]byte(img.body), &index) != nil {
			continue
		}
		for _, m := range index.Manifests {
			if m.Digest == digest {
				return true
			}
		}
	}
	return false
}

// buildkitIndex is the index BuildKit pushes: the image for one platform and, next to it,
// its provenance attestation under the platform unknown/unknown.
func buildkitIndex(t *testing.T, image, attestation string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     ociIndex,
		"manifests": []map[string]any{
			{"mediaType": ociManifest, "digest": image, "size": 1, "platform": map[string]string{"architecture": "amd64", "os": "linux"}},
			{
				"mediaType": ociManifest, "digest": attestation, "size": 1,
				"platform":    map[string]string{"architecture": "unknown", "os": "unknown"},
				"annotations": map[string]string{"vnd.docker.reference.type": "attestation-manifest", "vnd.docker.reference.digest": image},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

const sizeRepo = "loop-runtime-tenants/tn-1/proj-0a1b2c3d/api"

// The size of a BuildKit push is the size of the image inside its index; the provenance
// attestation next to it is not part of what a node pulls.
func TestImageSizeReadsTheImageInsideTheIndex(t *testing.T) {
	registry := &registryDouble{repo: sizeRepo, images: map[string]storedImage{
		"sha256:index":       {mediaType: ociIndex, body: buildkitIndex(t, "sha256:image", "sha256:attestation")},
		"sha256:image":       {mediaType: ociManifest, size: aws.Int64(700 << 20)},
		"sha256:attestation": {mediaType: ociManifest, size: aws.Int64(900 << 20)},
	}}
	got, err := ECR{API: registry}.ImageSize(context.Background(), sizeRepo, "sha256:index")
	if err != nil {
		t.Fatal(err)
	}
	if got != 700<<20 {
		t.Fatalf("size = %d, want the image's %d", got, 700<<20)
	}
}

// A single image manifest, without an index, is measured as it is.
func TestImageSizeOfAPlainManifest(t *testing.T) {
	registry := &registryDouble{repo: sizeRepo, images: map[string]storedImage{
		"sha256:image": {mediaType: ociManifest, size: aws.Int64(42)},
	}}
	got, err := ECR{API: registry}.ImageSize(context.Background(), sizeRepo, "sha256:image")
	if err != nil || got != 42 {
		t.Fatalf("size = %d, %v; want 42", got, err)
	}
}

// A size the registry cannot give is an error, never zero: a zero would let any image pass
// the cap.
func TestImageSizeFailsWhenTheRegistryCannotMeasureTheImage(t *testing.T) {
	cases := map[string]*registryDouble{
		"registry down":     {repo: sizeRepo, err: errors.New("connection refused")},
		"digest missing":    {repo: sizeRepo, images: map[string]storedImage{}},
		"size not reported": {repo: sizeRepo, images: map[string]storedImage{"sha256:image": {mediaType: ociManifest}}},
		"image of the index missing": {repo: sizeRepo, images: map[string]storedImage{
			"sha256:index": {mediaType: ociIndex, body: buildkitIndex(t, "sha256:image", "sha256:attestation")},
		}},
		"index with only an attestation": {repo: sizeRepo, images: map[string]storedImage{
			"sha256:index":       {mediaType: ociIndex, body: `{"schemaVersion":2,"manifests":[{"mediaType":"` + ociManifest + `","digest":"sha256:attestation","annotations":{"vnd.docker.reference.type":"attestation-manifest"}}]}`},
			"sha256:attestation": {mediaType: ociManifest, size: aws.Int64(1)},
		}},
	}
	for name, registry := range cases {
		t.Run(name, func(t *testing.T) {
			digest := "sha256:image"
			if _, ok := registry.images["sha256:index"]; ok {
				digest = "sha256:index"
			}
			if got, err := (ECR{API: registry}).ImageSize(context.Background(), sizeRepo, digest); err == nil {
				t.Fatalf("size = %d with no error, want an error", got)
			}
		})
	}
}

// deleteFails is the double with a registry that refuses every delete.
type deleteFails struct{ *registryDouble }

func (d *deleteFails) BatchDeleteImage(context.Context, *ecr.BatchDeleteImageInput, ...func(*ecr.Options)) (*ecr.BatchDeleteImageOutput, error) {
	return nil, errors.New("AccessDeniedException: not authorized to perform ecr:BatchDeleteImage")
}
