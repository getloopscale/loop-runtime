// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Image size cap: every plan caps the size of the image a build pushes (#681). A new
// account, on the starter plan, deploys the probe app, then sends a build whose image is
// past the starter cap. That build fails before any release, with a message that gives the
// image's size, the cap and the plan, and the app keeps serving its first release. The
// registry is listed before and after the refusal, read only, with the AWS credentials of
// the run: the refused image, its manifests and its signature are gone, and the first
// release's image is still there, whole.
//
// The account is new on every run, so the journey reads the starter cap whatever plan the
// validation tenant is on. The build script writes about 1.1 GiB of random bytes, which do
// not compress, so the image is past the 1 GiB cap. At the end the journey deletes the
// project, asks for the team's deletion and deletes the account's identity.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=image-size-cap
package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/getloopscale/loop-runtime/pkg/naming"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	imageCapProject = "image-cap"
	// imageCapBallast writes 1100 MiB of random bytes in the build stage; with the node base
	// image the image is past the starter cap of 1024 MiB.
	imageCapBallast = "head -c 1153433600 /dev/urandom > ballast.bin"
	// imageCapBuildTimeout covers writing and pushing the ballast on the staging host.
	imageCapBuildTimeout = 20 * time.Minute
)

var _ = Describe("Image size cap", Label("live", "dogfood", "image-size-cap"), Ordered, func() {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		env        Env
		browser    *Browser
		engine     *Engine
		identityID string
		tenantID   string
		created    bool
		firstBuild string
		appURL     string
		// The registry: the repository of the app's images, the listing after the first
		// release, the tag each build pushed (naming.BuildImageTag of its source and build)
		// and what the journey saw the refused build push before the API deleted it.
		registry   RegistryReader
		repo       string
		baseline   map[string]RepositoryImage
		firstTag   string
		refusedTag string
		pushed     = map[string]RepositoryImage{}
	)

	// waitBuild waits until a build ends and returns it, calling each poll first.
	waitBuild := func(step, id string, timeout time.Duration, each func(context.Context)) Build {
		GinkgoHelper()
		var ended Build
		Expect(WaitFor(ctx, step+": build "+id+" ends", timeout, pollInterval, func(ctx context.Context) (bool, string) {
			each(ctx)
			build, err := engine.GetBuild(ctx, id)
			if err != nil {
				return false, err.Error()
			}
			ended = build
			outcome := BuildOutcome(build.Status)
			return outcome == "succeeded" || outcome == "failed", "build status " + build.Status
		})).To(Succeed())
		return ended
	}

	// upload sends a build of bundle and returns the build and its source, the tag of its
	// image.
	upload := func(step string, bundle []byte) (string, string) {
		GinkgoHelper()
		manifest, err := ProbeAppManifest(imageCapProject)
		Expect(err).ToNot(HaveOccurred())
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		Expect(err).ToNot(HaveOccurred(), "%s: upload the source", step)
		id, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": imageCapProject, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
			}},
		})
		Expect(err).ToNot(HaveOccurred(), "%s: submit the build", step)
		By(fmt.Sprintf("%s: build %s submitted", step, id))
		return id, sourceID
	}
	noPoll := func(context.Context) {}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 40*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
		Expect(os.Getenv(TenantRepositoryPrefixEnv)).ToNot(BeEmpty(), "set %s: the journey lists the app's repository", TenantRepositoryPrefixEnv)
		var err error
		registry, err = NewRegistryReader(ctx)
		Expect(err).ToNot(HaveOccurred(), "the journey reads the registry with the AWS credentials of the run")

		email := SinkAddress("imagecap", time.Now())
		password, err := NewPassword()
		Expect(err).ToNot(HaveOccurred())
		var answer Response
		browser, answer, err = SignUp(ctx, env, email, password)
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.Status).To(Equal(http.StatusOK), "registration: %s", answer.Body)
		identityID, err = browser.IdentityID(ctx, env)
		Expect(err).ToNot(HaveOccurred())

		exchanged, err := browser.ExchangeSession(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		Expect(exchanged.Status).To(Equal(http.StatusOK), "the session of the new account was not exchanged for a token")
		token, _ := exchanged.JSON()["access_token"].(string)
		Expect(token).ToNot(BeEmpty())
		engine = NewEngine(env, token)

		var billing struct {
			Plan string `json:"plan"`
		}
		Expect(engine.json(ctx, http.MethodGet, "/api/v1/billing", nil, nil, &billing)).To(Succeed())
		Expect(billing.Plan).To(Equal("starter"), "a new account starts on the starter plan")
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed run still removes
		// what it created.
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Minute)
		defer stop()
		if created {
			if err := engine.DeleteProject(cleanup, imageCapProject); err != nil {
				GinkgoWriter.Printf("cleanup: could not delete the project %s: %v\n", imageCapProject, err)
			}
		}
		if tenantID != "" {
			if err := engine.json(cleanup, http.MethodDelete, "/api/v1/tenants/"+url.PathEscape(tenantID), idempotencyKey(), nil, nil); err != nil {
				GinkgoWriter.Printf("cleanup: could not ask for the deletion of team %s: %v\n", tenantID, err)
			}
		}
		if identityID != "" {
			if err := DeleteIdentity(cleanup, env.HTTPClient, KratosAdminURL(), identityID); err != nil {
				GinkgoWriter.Printf("cleanup: could not delete the identity %s: %v\n", identityID, err)
			}
		}
		cancel()
	})

	It("spec 1: the probe app deploys on the new account and serves", func() {
		target, err := engine.EnsureProject(ctx, imageCapProject)
		Expect(err).ToNot(HaveOccurred(), "spec 1: create the project %s", imageCapProject)
		Expect(target.Reused).To(BeFalse(), "spec 1: a new account has no other project")
		created, tenantID = true, target.TenantID

		bundle, err := ProbeAppBundle(imageCapProject)
		Expect(err).ToNot(HaveOccurred())
		var firstSource string
		firstBuild, firstSource = upload("spec 1", bundle)
		firstTag = naming.BuildImageTag(firstSource, firstBuild)
		build := waitBuild("spec 1", firstBuild, buildTimeout, noPoll)
		Expect(BuildOutcome(build.Status)).To(Equal("succeeded"), "spec 1: build %s: %s", firstBuild, build.Error)

		Expect(WaitFor(ctx, "spec 1: the release of build "+firstBuild+" serves /health", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, imageCapProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			if status.ActiveRelease == nil || status.ActiveRelease.BuildID != firstBuild || status.URL == "" {
				return false, "no active release of build " + firstBuild + " yet"
			}
			appURL = status.URL
			code, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return false, err.Error()
			}
			return code == http.StatusOK, fmt.Sprintf("GET /health: HTTP %d", code)
		})).To(Succeed())
	})

	It("spec 2: the registry holds the first release's index, its manifests and its signature", func() {
		Expect(appURL).ToNot(BeEmpty(), "spec 2 needs the app of spec 1")
		built, err := engine.GetBuild(ctx, firstBuild)
		Expect(err).ToNot(HaveOccurred(), "spec 2: read build %s", firstBuild)
		image := built.AppImage(ProbeApp)
		Expect(image).ToNot(BeEmpty(), "spec 2: build %s names no image for %s: %+v", firstBuild, ProbeApp, built.Apps)
		repo, err = RepositoryOfImage(image)
		Expect(err).ToNot(HaveOccurred(), "spec 2: the image of build %s", firstBuild)
		Expect(repo).To(HavePrefix(os.Getenv(TenantRepositoryPrefixEnv)+"/"+tenantID+"/"), "spec 2: the image of build %s is outside the tenant's repositories", firstBuild)
		baseline, err = ListRepository(ctx, registry, repo)
		Expect(err).ToNot(HaveOccurred(), "spec 2: list %s", repo)
		first, ok := ImageWithTag(baseline, firstTag)
		Expect(ok).To(BeTrue(), "spec 2: no image of %s is tagged %s, the first build's tag: %v", repo, firstTag, baseline)
		manifests, err := IndexManifests(ctx, registry, repo, first.Digest)
		Expect(err).ToNot(HaveOccurred(), "spec 2: the registry does not return the index %s", first.Digest)
		Expect(manifests).ToNot(BeEmpty(), "spec 2: the index %s lists no manifest", first.Digest)
		for _, manifest := range manifests {
			Expect(baseline).To(HaveKey(manifest), "spec 2: the index %s lists %s, which %s does not hold", first.Digest, manifest, repo)
		}
		_, signed := ImageWithTag(baseline, SignatureTags(first.Digest)[0])
		Expect(signed).To(BeTrue(), "spec 2: the first release's image %s has no signature in %s", first.Digest, repo)
		By(fmt.Sprintf("spec 2: %s holds %d manifests; the first release is %s", repo, len(baseline), first.Digest))
	})

	It("spec 3: a build whose image is past the starter cap fails before its release, saying why", func() {
		Expect(baseline).ToNot(BeEmpty(), "spec 3 needs the listing of spec 2")
		bundle, err := ProbeAppBundleWithBuild(imageCapProject, imageCapBallast)
		Expect(err).ToNot(HaveOccurred())
		id, refusedSource := upload("spec 3", bundle)
		refusedTag = naming.BuildImageTag(refusedSource, id)
		// What the build pushes lives in the registry only until the API measures and
		// deletes it, so each poll notes what was not there after the first release.
		build := waitBuild("spec 3", id, imageCapBuildTimeout, func(ctx context.Context) {
			now, err := ListRepository(ctx, registry, repo)
			if err != nil {
				GinkgoWriter.Printf("spec 3: list %s: %v\n", repo, err)
				return
			}
			for digest, image := range now {
				// The build's cache is not the refused image: every build exports one.
				if _, before := baseline[digest]; !before && !IsBuildCache(image) {
					pushed[digest] = image
				}
			}
		})

		Expect(BuildOutcome(build.Status)).To(Equal("failed"), "spec 3: build %s ended %s; an image past the cap must not be released", id, build.Status)
		Expect(build.Error).To(MatchRegexp(`The image of app "`+ProbeApp+`" is 1\.[0-9]{2} GiB, over the 1\.00 GiB image size limit of the Hobby plan`),
			"spec 3: the build's error does not give the image's size, the cap and the plan")
		Expect(build.Error).To(ContainSubstring("larger plan"), "spec 3: the build's error does not say what to do")
	})

	// The size in the refusal is read from the registry, so the refused image was there; the
	// listing after it must be the listing after the first release, manifest for manifest
	// and tag for tag, apart from the build cache, which the refused build exports too.
	It("spec 4: the registry no longer holds the refused image, its manifests or its signature, and keeps the first release's", func() {
		Expect(refusedTag).ToNot(BeEmpty(), "spec 4 needs the build of spec 3")
		after, err := ListRepository(ctx, registry, repo)
		Expect(err).ToNot(HaveOccurred(), "spec 4: list %s", repo)
		added, lost := RepositoryChangesApartFromCache(baseline, after)
		Expect(added).To(BeEmpty(), "spec 4: the refused build left these in %s", repo)
		Expect(lost).To(BeEmpty(), "spec 4: the refusal took these from %s", repo)
		_, left := ImageWithTag(after, refusedTag)
		Expect(left).To(BeFalse(), "spec 4: an image of %s is still tagged %s, the refused build's tag", repo, refusedTag)
		for digest, image := range pushed {
			By(fmt.Sprintf("spec 4: the refused build had pushed %s %v", digest, image.Tags))
			Expect(after).ToNot(HaveKey(digest), "spec 4: %s still holds %s, pushed by the refused build", repo, digest)
			for _, tag := range SignatureTags(digest) {
				_, signed := ImageWithTag(after, tag)
				Expect(signed).To(BeFalse(), "spec 4: %s still holds the tag %s of the refused image", repo, tag)
			}
		}
		if len(pushed) == 0 {
			By("spec 4: the refused image was deleted between two polls; the listing equal to spec 2's shows nothing of it is left")
		}
		first, _ := ImageWithTag(after, firstTag)
		manifests, err := IndexManifests(ctx, registry, repo, first.Digest)
		Expect(err).ToNot(HaveOccurred(), "spec 4: the registry no longer returns the first release's index %s", first.Digest)
		for _, manifest := range manifests {
			Expect(after).To(HaveKey(manifest), "spec 4: the first release's index lists %s, which %s lost", manifest, repo)
		}
	})

	It("spec 5: the app keeps serving its first release", func() {
		Expect(appURL).ToNot(BeEmpty(), "spec 5 needs the app of spec 1")
		status, err := engine.Status(ctx, imageCapProject, ProbeEnvironment)
		Expect(err).ToNot(HaveOccurred())
		Expect(status.ActiveRelease).ToNot(BeNil())
		Expect(status.ActiveRelease.BuildID).To(Equal(firstBuild), "spec 5: the active release is no longer the first build's")
		code, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
		Expect(err).ToNot(HaveOccurred())
		Expect(code).To(Equal(http.StatusOK), "spec 5: the app stopped serving")
	})
})
