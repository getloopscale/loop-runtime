// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Image size cap: every plan caps the size of the image a build pushes (#681). A new
// account, on the starter plan, deploys the probe app, then sends a build whose image is
// past the starter cap. That build fails before any release, with a message that gives the
// image's size, the cap and the plan, and the app keeps serving its first release.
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
	"time"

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
	)

	// waitBuild waits until a build ends and returns it.
	waitBuild := func(step, id string, timeout time.Duration) Build {
		GinkgoHelper()
		var ended Build
		Expect(WaitFor(ctx, step+": build "+id+" ends", timeout, pollInterval, func(ctx context.Context) (bool, string) {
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

	upload := func(step string, bundle []byte) string {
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
		return id
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 40*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)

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
			if err := engine.json(cleanup, http.MethodDelete, "/api/v1/projects/"+url.PathEscape(imageCapProject), idempotencyKey(), nil, nil); err != nil {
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
		firstBuild = upload("spec 1", bundle)
		build := waitBuild("spec 1", firstBuild, buildTimeout)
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

	It("spec 2: a build whose image is past the starter cap fails before its release, saying why", func() {
		Expect(appURL).ToNot(BeEmpty(), "spec 2 needs the app of spec 1")
		bundle, err := ProbeAppBundleWithBuild(imageCapProject, imageCapBallast)
		Expect(err).ToNot(HaveOccurred())
		id := upload("spec 2", bundle)
		build := waitBuild("spec 2", id, imageCapBuildTimeout)

		Expect(BuildOutcome(build.Status)).To(Equal("failed"), "spec 2: build %s ended %s; an image past the cap must not be released", id, build.Status)
		Expect(build.Error).To(MatchRegexp(`The image of app "`+ProbeApp+`" is 1\.[0-9]{2} GiB, over the 1\.00 GiB image size limit of the Hobby plan`),
			"spec 2: the build's error does not give the image's size, the cap and the plan")
		Expect(build.Error).To(ContainSubstring("larger plan"), "spec 2: the build's error does not say what to do")
	})

	It("spec 3: the app keeps serving its first release", func() {
		Expect(appURL).ToNot(BeEmpty(), "spec 3 needs the app of spec 1")
		status, err := engine.Status(ctx, imageCapProject, ProbeEnvironment)
		Expect(err).ToNot(HaveOccurred())
		Expect(status.ActiveRelease).ToNot(BeNil())
		Expect(status.ActiveRelease.BuildID).To(Equal(firstBuild), "spec 3: the active release is no longer the first build's")
		code, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
		Expect(err).ToNot(HaveOccurred())
		Expect(code).To(Equal(http.StatusOK), "spec 3: the app stopped serving")
	})
})
