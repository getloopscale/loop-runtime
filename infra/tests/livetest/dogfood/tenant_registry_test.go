// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
)

const (
	ociIndex    = "application/vnd.oci.image.index.v1+json"
	ociManifest = "application/vnd.oci.image.manifest.v1+json"
)

// registryPages answers DescribeImages one page at a time, as ECR does, and BatchGetImage
// with the manifest of a digest only when the caller accepts its media type: ECR's default
// accepted types are Docker schema types, which an OCI index is not.
type registryPages struct {
	pages     [][]ecrtypes.ImageDetail
	manifests map[string]ecrtypes.Image
	repos     []string
}

func (r *registryPages) DescribeImages(_ context.Context, in *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	r.repos = append(r.repos, aws.ToString(in.RepositoryName))
	page := 0
	if in.NextToken != nil {
		page = int(aws.ToString(in.NextToken)[0] - '0')
	}
	out := &ecr.DescribeImagesOutput{ImageDetails: r.pages[page]}
	if page+1 < len(r.pages) {
		out.NextToken = aws.String(string(rune('0' + page + 1)))
	}
	return out, nil
}

func (r *registryPages) DescribeRepositories(context.Context, *ecr.DescribeRepositoriesInput, ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
	return nil, errors.New("reading one repository lists no repository")
}

func (r *registryPages) BatchGetImage(_ context.Context, in *ecr.BatchGetImageInput, _ ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
	out := &ecr.BatchGetImageOutput{}
	for _, id := range in.ImageIds {
		image, ok := r.manifests[aws.ToString(id.ImageDigest)]
		if !ok {
			out.Failures = append(out.Failures, ecrtypes.ImageFailure{ImageId: &id, FailureCode: ecrtypes.ImageFailureCodeImageNotFound, FailureReason: aws.String("Requested image not found")})
			continue
		}
		if !slices.Contains(in.AcceptedMediaTypes, aws.ToString(image.ImageManifestMediaType)) {
			continue // returned to no caller that does not accept its type
		}
		out.Images = append(out.Images, image)
	}
	return out, nil
}

func detail(digest, mediaType string, tags ...string) ecrtypes.ImageDetail {
	return ecrtypes.ImageDetail{ImageDigest: aws.String(digest), ImageManifestMediaType: aws.String(mediaType), ImageTags: tags}
}

func indexImage(digest string, children ...string) ecrtypes.Image {
	var b strings.Builder
	b.WriteString(`{"schemaVersion":2,"mediaType":"` + ociIndex + `","manifests":[`)
	for i, child := range children {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"mediaType":"` + ociManifest + `","digest":"` + child + `","size":1}`)
	}
	b.WriteString(`]}`)
	return ecrtypes.Image{ImageId: &ecrtypes.ImageIdentifier{ImageDigest: aws.String(digest)}, ImageManifest: aws.String(b.String()), ImageManifestMediaType: aws.String(ociIndex)}
}

// tenantRepositories holds, per repository, the tags of its images. It lists repositories
// one per page, as a paginated ECR listing may, and answers a tag lookup the way ECR does: an
// image the repository does not hold is an ImageNotFoundException.
type tenantRepositories struct {
	tags map[string][]string
}

func (r *tenantRepositories) names() []string {
	names := make([]string, 0, len(r.tags))
	for name := range r.tags {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (r *tenantRepositories) DescribeRepositories(_ context.Context, in *ecr.DescribeRepositoriesInput, _ ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
	names := r.names()
	page := 0
	if in.NextToken != nil {
		page = int(aws.ToString(in.NextToken)[0] - '0')
	}
	out := &ecr.DescribeRepositoriesOutput{Repositories: []ecrtypes.Repository{{RepositoryName: aws.String(names[page])}}}
	if page+1 < len(names) {
		out.NextToken = aws.String(string(rune('0' + page + 1)))
	}
	return out, nil
}

func (r *tenantRepositories) DescribeImages(_ context.Context, in *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	repo := aws.ToString(in.RepositoryName)
	for _, id := range in.ImageIds {
		if slices.Contains(r.tags[repo], aws.ToString(id.ImageTag)) {
			return &ecr.DescribeImagesOutput{ImageDetails: []ecrtypes.ImageDetail{{ImageTags: []string{aws.ToString(id.ImageTag)}}}}, nil
		}
	}
	return nil, &ecrtypes.ImageNotFoundException{Message: aws.String("image not found")}
}

func (r *tenantRepositories) BatchGetImage(context.Context, *ecr.BatchGetImageInput, ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
	return nil, errors.New("finding a repository reads no manifest")
}

// The repository of a build's app is named by the project id, which the API does not return:
// it is the one repository of the tenant's app that holds the tag only that build pushed.
func TestRepositoryOfBuildIsTheTenantRepositoryHoldingTheBuildsTag(t *testing.T) {
	registry := &tenantRepositories{tags: map[string][]string{
		"loop-runtime-tenants/tn-1/proj-00000001/app":    {"c1-build-0000000000000001"},
		"loop-runtime-tenants/tn-1/proj-00000002/app":    {"c1-build-0000000000000002"},
		"loop-runtime-tenants/tn-1/proj-00000002/worker": {"c1-build-0000000000000002"},
		"loop-runtime-tenants/tn-2/proj-00000003/app":    {"c1-build-0000000000000002"},
	}}
	got, err := RepositoryOfBuild(context.Background(), registry, "loop-runtime-tenants", "tn-1", "app", "c1-build-0000000000000002")
	if err != nil {
		t.Fatal(err)
	}
	if got != "loop-runtime-tenants/tn-1/proj-00000002/app" {
		t.Errorf("RepositoryOfBuild = %q", got)
	}
}

// No repository holding the tag, or two of them, is an error: the journey must not read the
// images of a repository it only guessed.
func TestRepositoryOfBuildRefusesNoneAndTwo(t *testing.T) {
	registry := &tenantRepositories{tags: map[string][]string{
		"loop-runtime-tenants/tn-1/proj-00000001/app": {"shared"},
		"loop-runtime-tenants/tn-1/proj-00000002/app": {"shared"},
	}}
	for _, tag := range []string{"absent", "shared"} {
		if got, err := RepositoryOfBuild(context.Background(), registry, "loop-runtime-tenants", "tn-1", "app", tag); err == nil {
			t.Errorf("tag %s: RepositoryOfBuild = %q, want an error", tag, got)
		}
	}
}

// Every page of the listing is read, and each manifest keeps its tags and its media type.
func TestListRepositoryReadsEveryPage(t *testing.T) {
	api := &registryPages{pages: [][]ecrtypes.ImageDetail{
		{detail("sha256:index", ociIndex, "ch-1"), detail("sha256:image", ociManifest)},
		{detail("sha256:sig", ociManifest, "sha256-index.sig")},
	}}
	images, err := ListRepository(context.Background(), api, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if len(images) != 3 || !slices.Equal(images["sha256:index"].Tags, []string{"ch-1"}) ||
		images["sha256:image"].MediaType != ociManifest || !slices.Equal(images["sha256:sig"].Tags, []string{"sha256-index.sig"}) {
		t.Errorf("ListRepository = %+v", images)
	}
	if !slices.Equal(api.repos, []string{"repo", "repo"}) {
		t.Errorf("DescribeImages was asked about %v", api.repos)
	}
}

// A repository that cannot be listed is an error, never an empty repository: an empty one
// would pass for a registry with nothing left behind.
func TestListRepositoryFailsWhenTheRegistryDoes(t *testing.T) {
	_, err := ListRepository(context.Background(), failingRegistry{}, "repo")
	if err == nil || !strings.Contains(err.Error(), "repo") {
		t.Errorf("err = %v, want an error naming the repository", err)
	}
}

type failingRegistry struct{}

func (failingRegistry) DescribeRepositories(context.Context, *ecr.DescribeRepositoriesInput, ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
	return nil, errors.New("AccessDenied")
}

func (failingRegistry) DescribeImages(context.Context, *ecr.DescribeImagesInput, ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	return nil, errors.New("RepositoryNotFoundException")
}

func (failingRegistry) BatchGetImage(context.Context, *ecr.BatchGetImageInput, ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
	return nil, errors.New("RepositoryNotFoundException")
}

// The manifests of an index are read back from the registry, which returns the index only
// to a caller that accepts its media type.
func TestIndexManifestsReadsTheIndexBack(t *testing.T) {
	api := &registryPages{manifests: map[string]ecrtypes.Image{"sha256:index": indexImage("sha256:index", "sha256:image", "sha256:attestation")}}
	got, err := IndexManifests(context.Background(), api, "repo", "sha256:index")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"sha256:image", "sha256:attestation"}) {
		t.Errorf("IndexManifests = %v", got)
	}
}

// A digest the registry does not return, or returns as something other than an index, is an
// error.
func TestIndexManifestsFailsForAnythingButAnIndex(t *testing.T) {
	plain := ecrtypes.Image{ImageManifest: aws.String(`{"schemaVersion":2}`), ImageManifestMediaType: aws.String(ociManifest)}
	api := &registryPages{manifests: map[string]ecrtypes.Image{"sha256:image": plain}}
	for _, digest := range []string{"sha256:image", "sha256:missing"} {
		if _, err := IndexManifests(context.Background(), api, "repo", digest); err == nil {
			t.Errorf("IndexManifests(%s) answered no error", digest)
		}
	}
}

// cosign v2 tags the signature and the attestation of sha256:<hex> as sha256-<hex>.sig and
// sha256-<hex>.att.
func TestSignatureTagsAreCosignsLegacyTags(t *testing.T) {
	got := SignatureTags("sha256:abc")
	if !slices.Equal(got, []string{"sha256-abc.sig", "sha256-abc.att"}) {
		t.Errorf("SignatureTags = %v", got)
	}
}

func TestImageWithTagFindsTheTaggedManifest(t *testing.T) {
	images := map[string]RepositoryImage{
		"sha256:index": {Digest: "sha256:index", Tags: []string{"ch-1"}},
		"sha256:sig":   {Digest: "sha256:sig", Tags: []string{"sha256-index.sig"}},
	}
	if got, ok := ImageWithTag(images, "sha256-index.sig"); !ok || got.Digest != "sha256:sig" {
		t.Errorf("ImageWithTag = %+v, %v", got, ok)
	}
	if _, ok := ImageWithTag(images, "ch-2"); ok {
		t.Error("ImageWithTag found a tag nobody holds")
	}
}

// A manifest or a tag the second listing has and the first did not is added; one the first
// had and the second does not is lost. A tag that moved to another manifest is both.
func TestRepositoryChangesNamesAddedAndLostManifestsAndTags(t *testing.T) {
	before := map[string]RepositoryImage{
		"sha256:index": {Digest: "sha256:index", Tags: []string{"ch-1"}},
		"sha256:image": {Digest: "sha256:image"},
		"sha256:sig":   {Digest: "sha256:sig", Tags: []string{"sha256-index.sig"}},
	}
	if added, lost := RepositoryChanges(before, before); len(added) != 0 || len(lost) != 0 {
		t.Errorf("the same listing changed: added %v, lost %v", added, lost)
	}
	after := map[string]RepositoryImage{
		"sha256:index":   {Digest: "sha256:index", Tags: []string{"ch-1"}},
		"sha256:refused": {Digest: "sha256:refused", Tags: []string{"ch-2"}},
		"sha256:sig2":    {Digest: "sha256:sig2", Tags: []string{"sha256-index.sig"}},
	}
	added, lost := RepositoryChanges(before, after)
	wantAdded := []string{"sha256:refused", "sha256:refused tagged ch-2", "sha256:sig2", "sha256:sig2 tagged sha256-index.sig"}
	wantLost := []string{"sha256:image", "sha256:sig", "sha256:sig tagged sha256-index.sig"}
	if !slices.Equal(added, wantAdded) || !slices.Equal(lost, wantLost) {
		t.Errorf("added %v, want %v\nlost %v, want %v", added, wantAdded, lost, wantLost)
	}
}
