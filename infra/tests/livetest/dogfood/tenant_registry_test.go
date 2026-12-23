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

// The journey reads the repository from the image the build names for an app: the
// reference without the registry host and without the digest.
func TestRepositoryOfImageDropsTheHostAndTheDigest(t *testing.T) {
	got, err := RepositoryOfImage("123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-tenants/tn-1/proj-0a1b2c3d/app@sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if got != "loop-runtime-tenants/tn-1/proj-0a1b2c3d/app" {
		t.Errorf("RepositoryOfImage = %q", got)
	}
}

// A reference by tag, or one with no repository, is refused: the journey reads the image
// the release runs, which is pinned by digest.
func TestRepositoryOfImageRefusesWhatIsNotADigestReference(t *testing.T) {
	for _, image := range []string{"", "registry.test/loop-runtime-tenants/tn-1/proj-0a1b2c3d/app:c1", "registry.test@sha256:aa", "loop-runtime-tenants@sha256:aa"} {
		if got, err := RepositoryOfImage(image); err == nil {
			t.Errorf("RepositoryOfImage(%q) = %q, want an error", image, got)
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

// A build exports its cache to the buildcache tag of the app's repository, whether its
// image is released or refused. Apart from the cache, a refusal leaves the repository as it
// was: the new cache manifest is not an addition, the old one losing the tag is not a loss,
// and an image or tag the refusal really added or took still shows.
func TestRepositoryChangesApartFromCacheIgnoreOnlyTheCache(t *testing.T) {
	before := map[string]RepositoryImage{
		"sha256:release": {Digest: "sha256:release", Tags: []string{"v1"}},
		"sha256:cache1":  {Digest: "sha256:cache1", Tags: []string{"buildcache"}},
	}
	after := map[string]RepositoryImage{
		"sha256:release": {Digest: "sha256:release", Tags: []string{"v1"}},
		"sha256:cache1":  {Digest: "sha256:cache1"},
		"sha256:cache2":  {Digest: "sha256:cache2", Tags: []string{"buildcache"}},
	}
	if added, lost := RepositoryChangesApartFromCache(before, after); len(added) != 0 || len(lost) != 0 {
		t.Errorf("a new cache: added %v, lost %v; want none", added, lost)
	}
	if added, lost := RepositoryChangesApartFromCache(before, before); len(added) != 0 || len(lost) != 0 {
		t.Errorf("no new cache: added %v, lost %v; want none", added, lost)
	}

	after["sha256:refused"] = RepositoryImage{Digest: "sha256:refused", Tags: []string{"v2"}}
	delete(after, "sha256:release")
	added, lost := RepositoryChangesApartFromCache(before, after)
	if !slices.Equal(added, []string{"sha256:refused", "sha256:refused tagged v2"}) || !slices.Equal(lost, []string{"sha256:release", "sha256:release tagged v1"}) {
		t.Errorf("a real change: added %v, lost %v", added, lost)
	}
	if !IsBuildCache(after["sha256:cache2"]) || IsBuildCache(after["sha256:refused"]) {
		t.Error("IsBuildCache must tell the cache manifest from an image")
	}
}

// A new cache manifest that carries another tag besides buildcache is an addition: only the
// cache tag is set aside.
func TestRepositoryChangesApartFromCacheKeepsAnotherTagOnTheCache(t *testing.T) {
	after := map[string]RepositoryImage{"sha256:cache": {Digest: "sha256:cache", Tags: []string{"buildcache", "unexpected"}}}

	added, lost := RepositoryChangesApartFromCache(map[string]RepositoryImage{}, after)

	if !slices.Equal(added, []string{"sha256:cache", "sha256:cache tagged unexpected"}) || len(lost) != 0 {
		t.Errorf("added %v, lost %v; want the manifest and its other tag added", added, lost)
	}
}
