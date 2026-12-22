// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package imagecheck asks the tenant registry whether an image an earlier build signed is
// still there before a build reuses it (#73). A second build of a commit reuses the signed
// images of the first, because the commit tag is immutable; the lifecycle policy of the
// tenant repositories expires old images, and a reused digest the registry no longer holds
// leaves the pods unable to pull.
package imagecheck

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// RegistryAPI is the ECR calls the package makes: DescribeImages for whether an image
// exists and how large it is, BatchGetImage for the manifests an image index names, and
// BatchDeleteImage for an image over the plan's size cap.
type RegistryAPI interface {
	DescribeImages(ctx context.Context, in *ecr.DescribeImagesInput, opts ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error)
	BatchGetImage(ctx context.Context, in *ecr.BatchGetImageInput, opts ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error)
	BatchDeleteImage(ctx context.Context, in *ecr.BatchDeleteImageInput, opts ...func(*ecr.Options)) (*ecr.BatchDeleteImageOutput, error)
}

// ECR answers questions about the images in the repositories of the tenant registry.
type ECR struct {
	API RegistryAPI
}

// NewECRFromEnvironment returns the check with the default AWS configuration: the pod's
// IRSA role, AWS_REGION, and AWS_ENDPOINT_URL when it is set (the AWS emulator on staging).
func NewECRFromEnvironment(ctx context.Context) (ECR, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return ECR{}, fmt.Errorf("load AWS configuration for the tenant registry: %w", err)
	}
	return ECR{API: ecr.NewFromConfig(cfg)}, nil
}

// Holds reports whether repository holds digest. A missing image or repository is false;
// any other failure is an error.
func (e ECR) Holds(ctx context.Context, repository, digest string) (bool, error) {
	_, err := e.API.DescribeImages(ctx, &ecr.DescribeImagesInput{
		RepositoryName: aws.String(repository),
		ImageIds:       []ecrtypes.ImageIdentifier{{ImageDigest: aws.String(digest)}},
	})
	var noImage *ecrtypes.ImageNotFoundException
	var noRepository *ecrtypes.RepositoryNotFoundException
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &noImage), errors.As(err, &noRepository):
		return false, nil
	default:
		return false, fmt.Errorf("ask the tenant registry for %s@%s: %w", repository, digest, err)
	}
}

// SignedImageFinder is builds.SignedImageFinder, restated to keep this package free of the
// orchestrator.
type SignedImageFinder interface {
	FindSignedImages(ctx context.Context, tx db.DBTX, tenantID, projectID, commitSHA, sourceDigest string) (map[string]db.ReusedImage, error)
}

// PresentImages wraps a SignedImageFinder and leaves out every image the registry no
// longer holds, so its app is built again. A registry that does not answer fails the
// build: reusing a digest that may be gone and pushing over a tag that may still be there
// would both fail later, with a less useful error.
type PresentImages struct {
	Finder      SignedImageFinder
	Registry    ECR
	RegistryURL string // REGISTRY_URL: "<host>/<repository prefix>"
}

// FindSignedImages satisfies builds.SignedImageFinder.
func (p *PresentImages) FindSignedImages(ctx context.Context, tx db.DBTX, tenantID, projectID, commitSHA, sourceDigest string) (map[string]db.ReusedImage, error) {
	images, err := p.Finder.FindSignedImages(ctx, tx, tenantID, projectID, commitSHA, sourceDigest)
	if err != nil {
		return nil, err
	}
	for app, img := range images {
		held, err := p.Registry.Holds(ctx, repositoryName(p.RegistryURL, tenantID, projectID, app), img.Digest)
		if err != nil {
			return nil, err
		}
		if !held {
			delete(images, app)
		}
	}
	return images, nil
}

// repositoryName is the repository of an app's image as the build pushes it
// (naming.ImageTag), without the registry host and the tag.
func repositoryName(registryURL, tenantID, projectID, app string) string {
	ref := naming.ImageTag(strings.TrimSuffix(registryURL, "/"), tenantID, projectID, app, "tag")
	ref = strings.TrimSuffix(ref, ":tag")
	if i := strings.Index(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}
