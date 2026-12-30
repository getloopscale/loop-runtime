// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// fakeECR is one tenant's view of the registry: the client a session of that tenant gets. It
// decides each call as IAM decides it for a session of the tenant-registry role (infra-modules
// security/tenant-registry-role), so a call sequence the role's policy refuses fails here too:
//   - CreateRepository needs a path under the session's tenant and the owner tags naming that
//     tenant, and the TagResource it implies is allowed only on a repository with no tenant tag
//     yet. Creating a repository that already carries its tenant tag is refused with
//     AccessDenied, never answered with RepositoryAlreadyExists.
//   - ListTagsForResource and PutLifecyclePolicy need the repository's own tenant tag to name
//     the session's tenant, so a repository that does not exist is refused alike.
type fakeECR struct {
	tenant    string
	existing  map[string][]ecrtypes.Tag // repository name → its tags
	created   []*ecr.CreateRepositoryInput
	lifecycle map[string]string
	createErr error
	// readsAnyRepository lets ListTagsForResource read every repository that exists: a role
	// policy broader than the tenant-registry role's, against which the API's own owner check
	// is what keeps a build out of another tenant's repository.
	readsAnyRepository bool
	// createCalls counts every CreateRepository call, refused or not.
	createCalls int
	// beforeCreate runs at the start of each CreateRepository call: a concurrent build that
	// creates the repository first.
	beforeCreate func()
	// cachePushedAt is when each repository's buildcache tag was pushed.
	cachePushedAt map[string]time.Time
}

// errAccessDenied is the refusal IAM gives a session of the tenant-registry role.
var errAccessDenied = errors.New("api error AccessDeniedException: no identity-based policy allows it")

// ownPath reports whether name is under the session tenant's own repositories.
func (f *fakeECR) ownPath(name string) bool {
	return strings.HasPrefix(name, "loop-runtime-tenants/"+f.tenant+"/")
}

// ownRepository reports whether name exists and carries the session tenant's tag, the
// condition aws:ResourceTag/loopscale:tenant of the role's policy.
func (f *fakeECR) ownRepository(name string) bool {
	tags, ok := f.existing[name]
	return ok && f.ownPath(name) && tagValue(tags, TenantTagKey) == f.tenant
}

func (f *fakeECR) DescribeImages(_ context.Context, in *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	at, ok := f.cachePushedAt[aws.ToString(in.RepositoryName)]
	if !ok || len(in.ImageIds) != 1 || aws.ToString(in.ImageIds[0].ImageTag) != naming.BuildCacheTag {
		return nil, &ecrtypes.ImageNotFoundException{Message: aws.String("no such image")}
	}
	return &ecr.DescribeImagesOutput{ImageDetails: []ecrtypes.ImageDetail{{ImagePushedAt: &at}}}, nil
}

func (f *fakeECR) CreateRepository(_ context.Context, in *ecr.CreateRepositoryInput, _ ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error) {
	f.createCalls++
	if f.beforeCreate != nil {
		f.beforeCreate()
	}
	if f.createErr != nil {
		return nil, f.createErr
	}
	name := aws.ToString(in.RepositoryName)
	keys := map[string]bool{}
	for _, tag := range in.Tags {
		keys[aws.ToString(tag.Key)] = true
	}
	if !f.ownPath(name) || tagValue(in.Tags, TenantTagKey) != f.tenant || !keys[ProjectTagKey] || len(keys) != 2 {
		return nil, errAccessDenied
	}
	tags, ok := f.existing[name]
	if ok && tagValue(tags, TenantTagKey) != "" {
		// The implied ecr:TagResource: a repository that already carries a tenant tag is never tagged.
		return nil, errAccessDenied
	}
	if ok {
		return nil, &ecrtypes.RepositoryAlreadyExistsException{Message: aws.String("exists")}
	}
	f.created = append(f.created, in)
	f.existing[name] = in.Tags
	return &ecr.CreateRepositoryOutput{Repository: &ecrtypes.Repository{RepositoryName: in.RepositoryName, RepositoryArn: aws.String("arn:aws:ecr:us-east-1:123456789012:repository/" + name)}}, nil
}

func (f *fakeECR) ListTagsForResource(_ context.Context, in *ecr.ListTagsForResourceInput, _ ...func(*ecr.Options)) (*ecr.ListTagsForResourceOutput, error) {
	name := strings.SplitN(aws.ToString(in.ResourceArn), ":repository/", 2)[1]
	if _, exists := f.existing[name]; !f.ownRepository(name) && !(f.readsAnyRepository && exists) {
		return nil, errAccessDenied
	}
	return &ecr.ListTagsForResourceOutput{Tags: f.existing[name]}, nil
}

func (f *fakeECR) PutLifecyclePolicy(_ context.Context, in *ecr.PutLifecyclePolicyInput, _ ...func(*ecr.Options)) (*ecr.PutLifecyclePolicyOutput, error) {
	if !f.ownRepository(aws.ToString(in.RepositoryName)) {
		return nil, errAccessDenied
	}
	f.lifecycle[aws.ToString(in.RepositoryName)] = aws.ToString(in.LifecyclePolicyText)
	return &ecr.PutLifecyclePolicyOutput{}, nil
}

type fakeClients struct{ byTenant map[string]*fakeECR }

func (c *fakeClients) client(tenant string) RepositoryAPI {
	f, ok := c.byTenant[tenant]
	if !ok {
		f = &fakeECR{tenant: tenant, existing: map[string][]ecrtypes.Tag{}, lifecycle: map[string]string{}}
		c.byTenant[tenant] = f
	}
	return f
}

func newRepositories(t *testing.T) (*Repositories, *fakeClients) {
	t.Helper()
	clients := &fakeClients{byTenant: map[string]*fakeECR{}}
	r := &Repositories{
		Registry:  naming.TenantRegistry{Host: "123456789012.dkr.ecr.us-east-1.amazonaws.com", Prefix: "loop-runtime-tenants"},
		ClientFor: clients.client,
		Lifecycle: Lifecycle{UntaggedExpireDays: 7, KeepTaggedCount: 10},
		Account:   "123456789012",
		Region:    "us-east-1",
	}
	return r, clients
}

func tagValue(tags []ecrtypes.Tag, key string) string {
	for _, tag := range tags {
		if aws.ToString(tag.Key) == key {
			return aws.ToString(tag.Value)
		}
	}
	return ""
}

// A repository is created before the build pushes, through the tenant's own session, with
// immutable tags except the build cache, scan on push, encryption, the owner tags and the
// lifecycle policy.
func TestEnsureCreatesTheRepositoryWithItsSettingsThroughTheTenantsSession(t *testing.T) {
	r, clients := newRepositories(t)
	name, err := r.Ensure(context.Background(), "tn-a", "proj-0a1b2c3d", "api")
	if err != nil {
		t.Fatal(err)
	}
	if name != "loop-runtime-tenants/tn-a/proj-0a1b2c3d/api" {
		t.Errorf("Ensure = %q", name)
	}
	if len(clients.byTenant) != 1 || clients.byTenant["tn-a"] == nil {
		t.Fatalf("clients used: %v, want only tn-a's", clients.byTenant)
	}
	ecrA := clients.byTenant["tn-a"]
	if len(ecrA.created) != 1 {
		t.Fatalf("created %d repositories", len(ecrA.created))
	}
	in := ecrA.created[0]
	if in.ImageTagMutability != ecrtypes.ImageTagMutabilityImmutableWithExclusion ||
		len(in.ImageTagMutabilityExclusionFilters) != 1 ||
		aws.ToString(in.ImageTagMutabilityExclusionFilters[0].Filter) != naming.BuildCacheTag ||
		in.ImageTagMutabilityExclusionFilters[0].FilterType != ecrtypes.ImageTagMutabilityExclusionFilterTypeWildcard {
		t.Errorf("mutability %s with %+v: want immutable tags except %s", in.ImageTagMutability, in.ImageTagMutabilityExclusionFilters, naming.BuildCacheTag)
	}
	if in.ImageScanningConfiguration == nil || !in.ImageScanningConfiguration.ScanOnPush {
		t.Error("scan on push is off")
	}
	if in.EncryptionConfiguration == nil || in.EncryptionConfiguration.EncryptionType != ecrtypes.EncryptionTypeAes256 {
		t.Errorf("encryption = %+v, want AES256 with no key", in.EncryptionConfiguration)
	}
	if len(in.Tags) != 2 || tagValue(in.Tags, TenantTagKey) != "tn-a" || tagValue(in.Tags, ProjectTagKey) != "proj-0a1b2c3d" {
		t.Errorf("tags = %+v, want only the owner tags", in.Tags)
	}
	var policy struct {
		Rules []struct {
			Selection struct {
				TagStatus   string `json:"tagStatus"`
				CountType   string `json:"countType"`
				CountNumber int    `json:"countNumber"`
			} `json:"selection"`
		} `json:"rules"`
	}
	if err := json.Unmarshal([]byte(ecrA.lifecycle[name]), &policy); err != nil || len(policy.Rules) != 2 ||
		policy.Rules[0].Selection.TagStatus != "untagged" || policy.Rules[0].Selection.CountNumber != 7 ||
		policy.Rules[1].Selection.CountType != "imageCountMoreThan" || policy.Rules[1].Selection.CountNumber != 10 {
		t.Errorf("lifecycle policy = %s (%v)", ecrA.lifecycle[name], err)
	}
}

// With a KMS key configured the repository is encrypted with it.
func TestEnsureEncryptsWithTheConfiguredKey(t *testing.T) {
	r, clients := newRepositories(t)
	r.KMSKeyARN = "arn:aws:kms:us-east-1:123456789012:key/0a1b"
	if _, err := r.Ensure(context.Background(), "tn-a", "proj-0a1b2c3d", "api"); err != nil {
		t.Fatal(err)
	}
	enc := clients.byTenant["tn-a"].created[0].EncryptionConfiguration
	if enc.EncryptionType != ecrtypes.EncryptionTypeKms || aws.ToString(enc.KmsKey) != r.KMSKeyARN {
		t.Errorf("encryption = %+v", enc)
	}
}

// A second build of the same app finds its repository and keeps it, once the owner tags
// say it is this tenant's and this project's; the lifecycle policy is put again.
func TestEnsureKeepsTheRepositoryOfTheSameOwner(t *testing.T) {
	r, clients := newRepositories(t)
	ctx := context.Background()
	if _, err := r.Ensure(ctx, "tn-a", "proj-0a1b2c3d", "api"); err != nil {
		t.Fatal(err)
	}
	delete(clients.byTenant["tn-a"].lifecycle, "loop-runtime-tenants/tn-a/proj-0a1b2c3d/api")
	if _, err := r.Ensure(ctx, "tn-a", "proj-0a1b2c3d", "api"); err != nil {
		t.Fatal(err)
	}
	if got := len(clients.byTenant["tn-a"].created); got != 1 {
		t.Errorf("created %d repositories", got)
	}
	if got := clients.byTenant["tn-a"].createCalls; got != 1 {
		t.Errorf("CreateRepository called %d times: an existing repository is read, never created again", got)
	}
	if _, ok := clients.byTenant["tn-a"].lifecycle["loop-runtime-tenants/tn-a/proj-0a1b2c3d/api"]; !ok {
		t.Error("the lifecycle policy was not put on the existing repository")
	}
}

// A repository at the path whose owner tags name another project, or none (one the
// registry created on a push), is not used: the build fails loudly instead of pushing into it.
func TestEnsureRefusesARepositoryOfAnotherOwner(t *testing.T) {
	for _, tags := range [][]ecrtypes.Tag{
		nil,
		{{Key: aws.String(TenantTagKey), Value: aws.String("tn-a")}, {Key: aws.String(ProjectTagKey), Value: aws.String("proj-ffffffff")}},
	} {
		r, clients := newRepositories(t)
		f := clients.client("tn-a").(*fakeECR)
		f.existing["loop-runtime-tenants/tn-a/proj-0a1b2c3d/api"] = tags
		if _, err := r.Ensure(context.Background(), "tn-a", "proj-0a1b2c3d", "api"); err == nil {
			t.Errorf("tags %+v: a repository of another owner was used", tags)
		}
	}
	// Under a policy that lets the session read any repository, a repository at the path that
	// names another tenant is still refused, by the owner check.
	r, clients := newRepositories(t)
	f := clients.client("tn-a").(*fakeECR)
	f.readsAnyRepository = true
	f.existing["loop-runtime-tenants/tn-a/proj-0a1b2c3d/api"] = []ecrtypes.Tag{
		{Key: aws.String(TenantTagKey), Value: aws.String("tn-b")}, {Key: aws.String(ProjectTagKey), Value: aws.String("proj-0a1b2c3d")},
	}
	if _, err := r.Ensure(context.Background(), "tn-a", "proj-0a1b2c3d", "api"); err == nil || !strings.Contains(err.Error(), `tenant "tn-b"`) {
		t.Errorf("a repository tagged with another tenant: err = %v, want the owner check's refusal", err)
	}
}

// Two builds of a new app race: the other build creates the repository between this one's
// read and its create, which the role refuses because the repository now carries its tenant
// tag. The repository is the same owner's, so this build keeps it.
func TestEnsureKeepsTheRepositoryAConcurrentBuildCreated(t *testing.T) {
	r, clients := newRepositories(t)
	f := clients.client("tn-a").(*fakeECR)
	name := "loop-runtime-tenants/tn-a/proj-0a1b2c3d/api"
	f.beforeCreate = func() {
		if _, ok := f.existing[name]; !ok {
			f.existing[name] = []ecrtypes.Tag{
				{Key: aws.String(TenantTagKey), Value: aws.String("tn-a")},
				{Key: aws.String(ProjectTagKey), Value: aws.String("proj-0a1b2c3d")},
			}
		}
	}
	got, err := r.Ensure(context.Background(), "tn-a", "proj-0a1b2c3d", "api")
	if err != nil || got != name {
		t.Fatalf("Ensure = %q, %v", got, err)
	}
	if _, ok := f.lifecycle[name]; !ok {
		t.Error("the lifecycle policy was not put on the repository the other build created")
	}
}

// A refused create is an error naming the repository.
func TestEnsureReportsARefusedCreate(t *testing.T) {
	r, clients := newRepositories(t)
	clients.client("tn-a").(*fakeECR).createErr = errors.New("AccessDeniedException")
	_, err := r.Ensure(context.Background(), "tn-a", "proj-0a1b2c3d", "api")
	if err == nil || !strings.Contains(err.Error(), "loop-runtime-tenants/tn-a/proj-0a1b2c3d/api") {
		t.Errorf("err = %v", err)
	}
}
