// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package imagecheck

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
)

// The media types of an image index (OCI) and of a manifest list (Docker), which name
// one image manifest per platform instead of holding layers.
var indexMediaTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
}

// attestationReference is the annotation BuildKit puts on the provenance attestation it
// pushes inside the index, next to the image it describes.
const attestationReference = "attestation-manifest"

// imageIndex is the part of an image index ImageSize reads.
type imageIndex struct {
	Manifests []struct {
		Digest      string            `json:"digest"`
		Annotations map[string]string `json:"annotations"`
	} `json:"manifests"`
}

// ImageSize is the compressed size, in bytes, of the layers of the image at digest in
// repository, as ECR reports it (imageSizeInBytes). BuildKit pushes an index that holds
// the image and its provenance attestation: the size is that of the largest image the
// index names, which is what a node of that platform pulls, and the attestation does not
// count. A size the registry does not report is an error, never zero, because the caller
// compares it with a cap (#681).
func (e ECR) ImageSize(ctx context.Context, repository, digest string) (int64, error) {
	detail, err := e.describe(ctx, repository, digest)
	if err != nil {
		return 0, err
	}
	if !isIndex(aws.ToString(detail.ImageManifestMediaType)) {
		return reportedSize(repository, digest, detail)
	}

	images, err := e.indexedImages(ctx, repository, digest)
	if err != nil {
		return 0, err
	}
	var largest int64
	for _, image := range images {
		child, err := e.describe(ctx, repository, image)
		if err != nil {
			return 0, err
		}
		size, err := reportedSize(repository, image, child)
		if err != nil {
			return 0, err
		}
		largest = max(largest, size)
	}
	return largest, nil
}

// describe returns ECR's details of one digest; a missing digest is an error.
func (e ECR) describe(ctx context.Context, repository, digest string) (ecrtypes.ImageDetail, error) {
	out, err := e.API.DescribeImages(ctx, &ecr.DescribeImagesInput{
		RepositoryName: aws.String(repository),
		ImageIds:       []ecrtypes.ImageIdentifier{{ImageDigest: aws.String(digest)}},
	})
	if err != nil {
		return ecrtypes.ImageDetail{}, fmt.Errorf("describe %s@%s in the tenant registry: %w", repository, digest, err)
	}
	if len(out.ImageDetails) != 1 {
		return ecrtypes.ImageDetail{}, fmt.Errorf("describe %s@%s in the tenant registry: %d image details, want 1", repository, digest, len(out.ImageDetails))
	}
	return out.ImageDetails[0], nil
}

// indexedImages returns the digests of the images the index at digest names, without
// its attestations. An index that names no image is an error.
func (e ECR) indexedImages(ctx context.Context, repository, digest string) ([]string, error) {
	index, err := e.readIndex(ctx, repository, digest)
	if err != nil {
		return nil, err
	}
	var images []string
	for _, m := range index.Manifests {
		if m.Annotations["vnd.docker.reference.type"] == attestationReference {
			continue
		}
		images = append(images, m.Digest)
	}
	if len(images) == 0 {
		return nil, fmt.Errorf("the index %s@%s names no image, only attestations", repository, digest)
	}
	return images, nil
}

// indexedManifests returns every manifest digest the index at digest names.
func (e ECR) indexedManifests(ctx context.Context, repository, digest string) ([]string, error) {
	index, err := e.readIndex(ctx, repository, digest)
	if err != nil {
		return nil, err
	}
	digests := make([]string, 0, len(index.Manifests))
	for _, m := range index.Manifests {
		digests = append(digests, m.Digest)
	}
	return digests, nil
}

func (e ECR) readIndex(ctx context.Context, repository, digest string) (imageIndex, error) {
	out, err := e.API.BatchGetImage(ctx, &ecr.BatchGetImageInput{
		RepositoryName:     aws.String(repository),
		ImageIds:           []ecrtypes.ImageIdentifier{{ImageDigest: aws.String(digest)}},
		AcceptedMediaTypes: indexMediaTypes,
	})
	if err != nil {
		return imageIndex{}, fmt.Errorf("read the index %s@%s from the tenant registry: %w", repository, digest, err)
	}
	if len(out.Images) != 1 {
		reason := "no manifest returned"
		if len(out.Failures) > 0 {
			reason = string(out.Failures[0].FailureCode) + ": " + aws.ToString(out.Failures[0].FailureReason)
		}
		return imageIndex{}, fmt.Errorf("read the index %s@%s from the tenant registry: %s", repository, digest, reason)
	}
	var index imageIndex
	if err := json.Unmarshal([]byte(aws.ToString(out.Images[0].ImageManifest)), &index); err != nil {
		return imageIndex{}, fmt.Errorf("parse the index %s@%s: %w", repository, digest, err)
	}
	return index, nil
}

func isIndex(mediaType string) bool {
	for _, t := range indexMediaTypes {
		if strings.EqualFold(mediaType, t) {
			return true
		}
	}
	return false
}

func reportedSize(repository, digest string, detail ecrtypes.ImageDetail) (int64, error) {
	if detail.ImageSizeInBytes == nil {
		return 0, fmt.Errorf("the tenant registry reports no size for %s@%s", repository, digest)
	}
	return *detail.ImageSizeInBytes, nil
}

// DeleteImage deletes the image at digest from repository and everything the build pushed
// with it. For an index it deletes the index first and then every manifest it named, the
// provenance attestation included: ECR refuses to delete a manifest an index still names
// (ImageReferencedByManifestList). Then it deletes cosign's signature and SBOM
// attestation of the digest. Anything the registry no longer holds counts as deleted.
func (e ECR) DeleteImage(ctx context.Context, repository, digest string) error {
	detail, err := e.describe(ctx, repository, digest)
	if err != nil {
		return err
	}
	var children []string
	if isIndex(aws.ToString(detail.ImageManifestMediaType)) {
		if children, err = e.indexedManifests(ctx, repository, digest); err != nil {
			return err
		}
	}
	if err := e.deleteDigests(ctx, repository, []string{digest}); err != nil {
		return err
	}
	if len(children) > 0 {
		if err := e.deleteDigests(ctx, repository, children); err != nil {
			return err
		}
	}
	return e.deleteCosignArtifacts(ctx, repository, digest)
}

// cosignTagSuffixes are the tags cosign v2 pushes next to a digest it signs or attests
// (infra/images/cosign-signer pins v2.6.5, which writes no OCI referrers): the signature
// and the SBOM attestation.
var cosignTagSuffixes = []string{".sig", ".att"}

// deleteCosignArtifacts deletes the signature and the attestation cosign pushed for
// digest, under the tags sha256-<hex>.sig and sha256-<hex>.att. A tag that does not exist,
// such as .att when attest is off, counts as deleted.
func (e ECR) deleteCosignArtifacts(ctx context.Context, repository, digest string) error {
	base := strings.Replace(digest, ":", "-", 1)
	ids := make([]ecrtypes.ImageIdentifier, 0, len(cosignTagSuffixes))
	for _, suffix := range cosignTagSuffixes {
		ids = append(ids, ecrtypes.ImageIdentifier{ImageTag: aws.String(base + suffix)})
	}
	return e.batchDelete(ctx, repository, ids)
}

func (e ECR) deleteDigests(ctx context.Context, repository string, digests []string) error {
	ids := make([]ecrtypes.ImageIdentifier, 0, len(digests))
	for _, d := range digests {
		ids = append(ids, ecrtypes.ImageIdentifier{ImageDigest: aws.String(d)})
	}
	return e.batchDelete(ctx, repository, ids)
}

// batchDelete deletes ids from repository; an image that is not there counts as deleted.
func (e ECR) batchDelete(ctx context.Context, repository string, ids []ecrtypes.ImageIdentifier) error {
	out, err := e.API.BatchDeleteImage(ctx, &ecr.BatchDeleteImageInput{RepositoryName: aws.String(repository), ImageIds: ids})
	if err != nil {
		return fmt.Errorf("delete images from %s in the tenant registry: %w", repository, err)
	}
	for _, f := range out.Failures {
		if f.FailureCode == ecrtypes.ImageFailureCodeImageNotFound {
			continue
		}
		var failed string
		if f.ImageId != nil {
			failed = aws.ToString(f.ImageId.ImageDigest) + aws.ToString(f.ImageId.ImageTag)
		}
		return fmt.Errorf("delete %s in %s of the tenant registry: %s: %s", failed, repository, f.FailureCode, aws.ToString(f.FailureReason))
	}
	return nil
}
