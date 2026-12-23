// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package imagecheck

import (
	"github.com/getloopscale/loop-runtime/pkg/naming"

	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// fakeECR holds the digests each repository still has.
type fakeECR struct {
	images map[string]map[string]bool
	err    error
	asked  []string
}

func (f *fakeECR) DescribeImages(_ context.Context, in *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	repo, digest := aws.ToString(in.RepositoryName), aws.ToString(in.ImageIds[0].ImageDigest)
	f.asked = append(f.asked, repo+"@"+digest)
	if f.err != nil {
		return nil, f.err
	}
	if !f.images[repo][digest] {
		return nil, &ecrtypes.ImageNotFoundException{Message: aws.String("not found")}
	}
	return &ecr.DescribeImagesOutput{ImageDetails: []ecrtypes.ImageDetail{{ImageDigest: aws.String(digest)}}}, nil
}

// BatchDeleteImage is not part of the existence check: a call is a test failure.
func (f *fakeECR) BatchDeleteImage(context.Context, *ecr.BatchDeleteImageInput, ...func(*ecr.Options)) (*ecr.BatchDeleteImageOutput, error) {
	return nil, errors.New("the existence check must not delete")
}

// BatchGetImage is not part of the existence check: a call is a test failure.
func (f *fakeECR) BatchGetImage(context.Context, *ecr.BatchGetImageInput, ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
	return nil, errors.New("the existence check must not read manifests")
}

type fixedFinder map[string]db.ReusedImage

func (f fixedFinder) FindSignedImages(context.Context, db.DBTX, string, string, naming.ProjectRef, string, string) (map[string]db.ReusedImage, error) {
	out := make(map[string]db.ReusedImage, len(f))
	for k, v := range f {
		out[k] = v
	}
	return out, nil
}

// A second build of a commit reuses the images an earlier build signed. The lifecycle
// policy of the tenant repositories expires old images, so an image the registry no longer
// holds is left out and its app is built again (#73).
func TestPresentImagesLeavesOutAnImageTheRegistryExpired(t *testing.T) {
	registry := &fakeECR{images: map[string]map[string]bool{
		"loop-runtime-tenants/tn-1/proj-0a1b2c3d/api": {"sha256:kept": true},
	}}
	finder := &PresentImages{
		Finder:      fixedFinder{"api": {Digest: "sha256:kept"}, "web": {Digest: "sha256:expired"}},
		RegistryFor: tenantECR(t, "tn-1", registry),
		RegistryURL: "123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-tenants",
	}
	got, err := finder.FindSignedImages(context.Background(), nil, "tn-1", "shop", "proj-0a1b2c3d", "abc123", "d1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["api"]; !ok || len(got) != 1 {
		t.Fatalf("reused images = %v, want only api", got)
	}
	want := map[string]bool{
		"loop-runtime-tenants/tn-1/proj-0a1b2c3d/api@sha256:kept":    true,
		"loop-runtime-tenants/tn-1/proj-0a1b2c3d/web@sha256:expired": true,
	}
	for _, a := range registry.asked {
		if !want[a] {
			t.Errorf("asked the registry for %s", a)
		}
	}
}

// A registry that cannot answer fails the build loudly: reusing a digest that may be gone
// would fail later.
func TestPresentImagesFailsWhenTheRegistryDoesNotAnswer(t *testing.T) {
	finder := &PresentImages{
		Finder:      fixedFinder{"api": {Digest: "sha256:kept"}},
		RegistryFor: tenantECR(t, "tn-1", &fakeECR{err: errors.New("AccessDenied")}),
		RegistryURL: "172.29.0.1:9597/loop-runtime-tenants",
	}
	if _, err := finder.FindSignedImages(context.Background(), nil, "tn-1", "shop", "proj-0a1b2c3d", "abc123", "d1"); err == nil {
		t.Fatal("an unanswered registry check passed")
	}
}

// The image a build reuses is checked in the repository of the project row the build was
// recorded under: an image a deleted project of the same name pushed is not there.
func TestPresentImagesAsksTheRepositoryOfTheProjectID(t *testing.T) {
	registry := &fakeECR{images: map[string]map[string]bool{
		"loop-runtime-tenants/tn-1/proj-0a1b2c3d/api": {"sha256:kept": true},
	}}
	finder := &PresentImages{
		Finder:      fixedFinder{"api": {Digest: "sha256:kept"}},
		RegistryFor: tenantECR(t, "tn-1", registry),
		RegistryURL: "172.29.0.1:9597/loop-runtime-tenants",
	}
	got, err := finder.FindSignedImages(context.Background(), nil, "tn-1", "shop", "proj-ffffffff", "abc123", "d1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("reused %v from another project's repository", got)
	}
}
