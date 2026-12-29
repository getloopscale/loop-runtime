// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Tenant registry isolation: the API acts on a tenant's image repositories only through a
// session of the tenant-registry role tagged loopscale:tenant=<tenant>, and that role's policy
// reaches only <prefix>/<that tenant>/ (getloopscale/loop-runtime#1251). The journey acts as
// the deployed API does: it asks the core cluster for a token of the API's service account,
// assumes the API's AWS role with it, and from there the tenant-registry role once per tenant,
// for two tenants of its own, A and B. Then:
//   - spec 1, the happy path: each session creates its tenant's repository with the API's
//     request and owner tags, A pushes an image to its own repository through the registry
//     with A's authorization token, as a build of A pushes, and lists it;
//   - spec 2: A's session creating a repository under B's path, creating one under its own
//     path tagged with B, and tagging B's repository are each refused with AccessDenied;
//   - spec 3: A's session deleting B's repository is refused with AccessDenied, and B's
//     repository is still there;
//
// The role grants no ecr:DescribeRepositories, and the API never calls it: the journey names B's
// repository by the ARN its create returned and reads it back with ListTagsForResource, which
// the role allows on a repository carrying the session's own tenant tag.
//   - spec 4: A's authorization token pushing to B's repository is refused by the registry
//     with 403 DENIED, and so is the ECR layer upload call with A's session; B's repository
//     holds no image;
//   - spec 5: B pushes an image to its own repository and pulls it back, and A's token
//     pulling it is refused by the registry with 403 DENIED, as are A's BatchGetImage and
//     DescribeImages calls on B's repository.
//
// At the end (spec 6) each session deletes its own repository, which is the last happy path
// step.
//
// The tenants are the journey's own (tn-rgv-a-<run>, tn-rgv-b-<run>), so no platform tenant
// is touched. A repository the run leaves behind is swept by the API: its project id names
// no project (registrycleanup.Loop.Sweep).
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=tenant-registry-isolation
package dogfood

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// tenantRegistryApp is the app level of the journey's repositories.
const tenantRegistryApp = "app"

var _ = Describe("Tenant registry isolation", Label("live", "dogfood", "tenant-registry-isolation"), Ordered, func() {
	var (
		ctx       context.Context
		cancel    context.CancelFunc
		access    TenantRegistryAccess
		registry  *http.Client
		tenantA   string
		tenantB   string
		projectA  string
		projectB  string
		repoA     string
		repoB     string
		arnB      string
		ecrA      *ecr.Client
		ecrB      *ecr.Client
		createdA  bool
		createdB  bool
		pushedTag string
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
		core := os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the API's configuration and service account are read on core", CoreContextEnv)
		var err error
		access, err = ReadTenantRegistryAccess(ctx, HostKubectl, core)
		Expect(err).ToNot(HaveOccurred(), "the journey acts on the tenant registry as the deployed API")
		registry, err = RegistryHTTPClient()
		Expect(err).ToNot(HaveOccurred())

		run := make([]byte, 4)
		_, err = rand.Read(run)
		Expect(err).ToNot(HaveOccurred())
		suffix := hex.EncodeToString(run)
		tenantA, tenantB = "tn-rgv-a-"+suffix, "tn-rgv-b-"+suffix
		projectA, projectB = "proj-"+suffix, "proj-"+hex.EncodeToString([]byte{run[3], run[2], run[1], run[0]})
		repoA = access.Prefix + "/" + tenantA + "/" + projectA + "/" + tenantRegistryApp
		repoB = access.Prefix + "/" + tenantB + "/" + projectB + "/" + tenantRegistryApp

		// The run's AWS configuration gives the region and the endpoint (the emulator's on
		// staging); every call below signs with a session the API would hold.
		base, err := config.LoadDefaultConfig(ctx)
		Expect(err).ToNot(HaveOccurred())
		apiCreds, err := APISession(ctx, HostKubectl, sts.NewFromConfig(base, func(o *sts.Options) { o.Credentials = aws.AnonymousCredentials{} }), core, access)
		Expect(err).ToNot(HaveOccurred(), "assume the API's role with its service account's token")
		asAPI := sts.NewFromConfig(WithCredentials(base, apiCreds))
		credsA, err := TenantSession(ctx, asAPI, access, tenantA)
		Expect(err).ToNot(HaveOccurred(), "the API's role assumes the tenant-registry role for A")
		credsB, err := TenantSession(ctx, asAPI, access, tenantB)
		Expect(err).ToNot(HaveOccurred(), "the API's role assumes the tenant-registry role for B")
		ecrA, ecrB = ecr.NewFromConfig(WithCredentials(base, credsA)), ecr.NewFromConfig(WithCredentials(base, credsB))
		By(fmt.Sprintf("tenants %s and %s, repositories %s and %s", tenantA, tenantB, repoA, repoB))
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed run still removes
		// what it created, each repository through its own tenant's session.
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		for _, owned := range []struct {
			created bool
			api     *ecr.Client
			repo    string
		}{{createdA, ecrA, repoA}, {createdB, ecrB, repoB}} {
			if !owned.created {
				continue
			}
			if _, err := owned.api.DeleteRepository(cleanup, &ecr.DeleteRepositoryInput{RepositoryName: aws.String(owned.repo), Force: true}); err != nil {
				GinkgoWriter.Printf("cleanup: could not delete %s: %v\n", owned.repo, err)
			}
		}
		cancel()
	})

	It("spec 1: each tenant creates its own repository, and A pushes to its own and lists the image", func() {
		_, err := ecrA.CreateRepository(ctx, CreateTenantRepositoryInput(repoA, tenantA, projectA, access.KMSKeyARN))
		Expect(err).ToNot(HaveOccurred(), "spec 1: A creates %s", repoA)
		createdA = true
		createdRepoB, err := ecrB.CreateRepository(ctx, CreateTenantRepositoryInput(repoB, tenantB, projectB, access.KMSKeyARN))
		Expect(err).ToNot(HaveOccurred(), "spec 1: B creates %s", repoB)
		createdB = true
		Expect(createdRepoB.Repository).ToNot(BeNil(), "spec 1: the create of %s returned no repository", repoB)
		arnB = aws.ToString(createdRepoB.Repository.RepositoryArn)
		Expect(arnB).To(HaveSuffix(":repository/"+repoB), "spec 1: the ARN of %s", repoB)

		authA, err := RegistryAuthorization(ctx, ecrA)
		Expect(err).ToNot(HaveOccurred(), "spec 1: A's registry authorization")
		pushedTag = "rgv-" + tenantA
		digest, err := PushProbeImage(ctx, registry, access.RegistryHost, repoA, authA, pushedTag)
		Expect(err).ToNot(HaveOccurred(), "spec 1: A pushes to its own repository %s", repoA)

		images, err := ListRepository(ctx, ecrA, repoA)
		Expect(err).ToNot(HaveOccurred(), "spec 1: A lists %s", repoA)
		image, ok := ImageWithTag(images, pushedTag)
		Expect(ok).To(BeTrue(), "spec 1: %s holds no image tagged %s: %v", repoA, pushedTag, images)
		Expect(image.Digest).To(Equal(digest), "spec 1: the image tagged %s is not the one A pushed", pushedTag)
	})

	It("spec 2: A cannot create or tag a repository of B", func() {
		Expect(createdB).To(BeTrue(), "spec 2 needs B's repository of spec 1")
		underB := access.Prefix + "/" + tenantB + "/" + projectA + "/other"
		_, err := ecrA.CreateRepository(ctx, CreateTenantRepositoryInput(underB, tenantA, projectA, access.KMSKeyARN))
		Expect(IsAccessDenied(err)).To(BeTrue(), "spec 2: A creating %s under B's path: err = %v, want AccessDenied", underB, err)

		ownPathTaggedB := access.Prefix + "/" + tenantA + "/" + projectA + "/tagged-b"
		_, err = ecrA.CreateRepository(ctx, CreateTenantRepositoryInput(ownPathTaggedB, tenantB, projectA, access.KMSKeyARN))
		Expect(IsAccessDenied(err)).To(BeTrue(), "spec 2: A creating %s tagged with B: err = %v, want AccessDenied", ownPathTaggedB, err)

		_, err = ecrA.TagResource(ctx, &ecr.TagResourceInput{
			ResourceArn: aws.String(arnB),
			Tags:        []ecrtypes.Tag{{Key: aws.String(TenantTagKey), Value: aws.String(tenantA)}},
		})
		Expect(IsAccessDenied(err)).To(BeTrue(), "spec 2: A tagging %s: err = %v, want AccessDenied", repoB, err)
	})

	It("spec 3: A cannot delete a repository of B, which stays", func() {
		Expect(createdB).To(BeTrue(), "spec 3 needs B's repository of spec 1")
		_, err := ecrA.DeleteRepository(ctx, &ecr.DeleteRepositoryInput{RepositoryName: aws.String(repoB), Force: true})
		Expect(IsAccessDenied(err)).To(BeTrue(), "spec 3: A deleting %s: err = %v, want AccessDenied", repoB, err)
		owner, err := ecrB.ListTagsForResource(ctx, &ecr.ListTagsForResourceInput{ResourceArn: aws.String(arnB)})
		Expect(err).ToNot(HaveOccurred(), "spec 3: %s is gone after A's refused delete", repoB)
		Expect(owner.Tags).To(ContainElement(ecrtypes.Tag{Key: aws.String(TenantTagKey), Value: aws.String(tenantB)}), "spec 3: the owner tags of %s", repoB)
	})

	It("spec 4: A's build credential cannot push to a repository of B", func() {
		Expect(createdB).To(BeTrue(), "spec 4 needs B's repository of spec 1")
		authA, err := RegistryAuthorization(ctx, ecrA)
		Expect(err).ToNot(HaveOccurred(), "spec 4: A's registry authorization")
		_, err = PushProbeImage(ctx, registry, access.RegistryHost, repoB, authA, "rgv-cross-"+tenantA)
		Expect(IsRegistryDenied(err)).To(BeTrue(), "spec 4: A pushing to %s through the registry: err = %v, want 403 DENIED", repoB, err)

		_, err = ecrA.InitiateLayerUpload(ctx, &ecr.InitiateLayerUploadInput{RepositoryName: aws.String(repoB)})
		Expect(IsAccessDenied(err)).To(BeTrue(), "spec 4: A's ECR layer upload to %s: err = %v, want AccessDenied", repoB, err)

		images, err := ListRepository(ctx, ecrB, repoB)
		Expect(err).ToNot(HaveOccurred(), "spec 4: B lists %s", repoB)
		Expect(images).To(BeEmpty(), "spec 4: %s holds images after A's refused push", repoB)
	})

	It("spec 5: A cannot read an image of B, which B reads", func() {
		Expect(createdB).To(BeTrue(), "spec 5 needs B's repository of spec 1")
		authB, err := RegistryAuthorization(ctx, ecrB)
		Expect(err).ToNot(HaveOccurred(), "spec 5: B's registry authorization")
		tagB := "rgv-" + tenantB
		digest, err := PushProbeImage(ctx, registry, access.RegistryHost, repoB, authB, tagB)
		Expect(err).ToNot(HaveOccurred(), "spec 5: B pushes to its own repository %s", repoB)
		read, err := PullManifest(ctx, registry, access.RegistryHost, repoB, authB, tagB)
		Expect(err).ToNot(HaveOccurred(), "spec 5: B pulls its own image from %s", repoB)
		Expect(read).To(Equal(digest))

		authA, err := RegistryAuthorization(ctx, ecrA)
		Expect(err).ToNot(HaveOccurred(), "spec 5: A's registry authorization")
		_, err = PullManifest(ctx, registry, access.RegistryHost, repoB, authA, tagB)
		Expect(IsRegistryDenied(err)).To(BeTrue(), "spec 5: A pulling %s:%s through the registry: err = %v, want 403 DENIED", repoB, tagB, err)

		_, err = ecrA.BatchGetImage(ctx, &ecr.BatchGetImageInput{RepositoryName: aws.String(repoB), ImageIds: []ecrtypes.ImageIdentifier{{ImageTag: aws.String(tagB)}}})
		Expect(IsAccessDenied(err)).To(BeTrue(), "spec 5: A's BatchGetImage on %s: err = %v, want AccessDenied", repoB, err)
		_, err = ecrA.DescribeImages(ctx, &ecr.DescribeImagesInput{RepositoryName: aws.String(repoB)})
		Expect(IsAccessDenied(err)).To(BeTrue(), "spec 5: A's DescribeImages on %s: err = %v, want AccessDenied", repoB, err)
	})

	It("spec 6: each tenant deletes its own repository", func() {
		Expect(createdA && createdB).To(BeTrue(), "spec 6 needs the repositories of spec 1")
		_, err := ecrA.DeleteRepository(ctx, &ecr.DeleteRepositoryInput{RepositoryName: aws.String(repoA), Force: true})
		Expect(err).ToNot(HaveOccurred(), "spec 6: A deletes %s", repoA)
		createdA = false
		_, err = ecrB.DeleteRepository(ctx, &ecr.DeleteRepositoryInput{RepositoryName: aws.String(repoB), Force: true})
		Expect(err).ToNot(HaveOccurred(), "spec 6: B deletes %s", repoB)
		createdB = false
	})
})
