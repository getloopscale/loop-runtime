// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Build cache reuse: every build exports its layer cache to the buildcache tag of the app's
// repository and imports it at the start of the next build (getloopscale/loop-runtime#1251).
// Each build runs its own BuildKit daemon, so a step a build answers from the cache was
// answered from the registry.
//
// The API reuses an image by source, so a second build of the same source never reaches
// BuildKit. The journey builds the probe app twice, from two sources that differ only in
// NOTES.txt, a file the bundle's .dockerignore leaves out of the build context: two sources
// for the API, one build context for BuildKit. Then:
//   - spec 1: the first build succeeds and the app's repository holds a buildcache tag;
//   - spec 2: the second build runs BuildKit (it was not reused), imports the cache from that
//     tag, and answers every step of the build stage after FROM from it: WORKDIR, COPY . .
//     and the dependency install.
//
// The first build also proves that a build completes before its image has an SBOM
// (getloopscale/loop-runtime#1904): as soon as its release is written, its app's SBOM is
// pending; then, in spec 3, after the second build has run, the SBOM the reconciler made is
// ready and downloads as a CycloneDX document with as many components as the API reports.
//
// The steps are read from BuildKit's progress in the build's log, through the API's admin
// route: the public route keeps only the pipeline's milestones. At the end the journey
// deletes its project.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=build-cache-reuse
package dogfood

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/pkg/naming"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// cacheReuseProjectPrefix starts the name of the journey's own project; it is deleted at the
// end. Each run adds a random suffix, so a project and signed images an interrupted run left
// behind are never this run's: the bundles name the project, and an image of a leftover
// source would be reused instead of built.
const cacheReuseProjectPrefix = "cache-reuse-"

// sbomReadyTimeout bounds the wait for an SBOM once spec 2 has run: a reconciler pass every
// 15 s and a scan of about a minute, with room for a retry of the scan.
const sbomReadyTimeout = 5 * time.Minute

var _ = Describe("Build cache reuse", Label("live", "dogfood", "build-cache-reuse"), Ordered, func() {
	var (
		ctx         context.Context
		cancel      context.CancelFunc
		env         Env
		engine      *Engine
		target      ProbeTarget
		created     bool
		apiBase     string
		operator    string
		registry    RegistryReader
		repo        string
		firstSource string
		firstBuild  string
	)

	// sbomAtRelease reads the SBOM of the probe app of build id from the moment its release is
	// written, every second, and returns the first answer. The build's workflow is done once
	// the build leaves RUNNING, and its release app rows are written with the release, while
	// the build is RELEASING: the first read comes within a second or two of that write, and
	// no scan ends that fast (a reconciler pass every 15 s, then a pod that pulls the scanner
	// and reads the image).
	sbomAtRelease := func(step, id string) AppSBOM {
		GinkgoHelper()
		var first AppSBOM
		Expect(WaitFor(ctx, step+": build "+id+" has its release", buildTimeout, time.Second, func(ctx context.Context) (bool, string) {
			got, err := engine.GetBuild(ctx, id)
			if err != nil {
				return false, err.Error()
			}
			if BuildOutcome(got.Status) == "failed" {
				Fail(fmt.Sprintf("%s: build %s ended %s: %s", step, id, got.Status, got.Error))
			}
			status := strings.ToUpper(got.Status)
			if status != "RELEASING" && status != "SUCCEEDED" {
				return false, "build status " + got.Status
			}
			sboms, err := engine.BuildSBOMs(ctx, id)
			var refusal *EngineRefusal
			if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound && status == "RELEASING" {
				return false, "the release of build " + id + " is not written yet"
			}
			if err != nil {
				Fail(fmt.Sprintf("%s: read the SBOM of build %s (status %s): %v", step, id, got.Status, err))
			}
			var ok bool
			if first, ok = SBOMOfApp(sboms, ProbeApp); !ok {
				Fail(fmt.Sprintf("%s: build %s lists no SBOM for %s: %+v", step, id, ProbeApp, sboms))
			}
			return true, ""
		})).To(Succeed())
		return first
	}

	// build uploads bundle, submits a build of it and waits for it to succeed. With atRelease
	// it calls it once the build's release is written.
	build := func(step string, bundle []byte, atRelease func(id string)) (string, string) {
		GinkgoHelper()
		manifest, err := ProbeAppManifest(target.Name)
		Expect(err).ToNot(HaveOccurred())
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		Expect(err).ToNot(HaveOccurred(), "%s: upload the source", step)
		id, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": target.Name, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
			}},
		})
		Expect(err).ToNot(HaveOccurred(), "%s: submit the build", step)
		By(fmt.Sprintf("%s: build %s of source %s submitted", step, id, sourceID))
		if atRelease != nil {
			atRelease(id)
		}
		Expect(WaitFor(ctx, step+": build "+id+" succeeds", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			got, err := engine.GetBuild(ctx, id)
			if err != nil {
				return false, err.Error()
			}
			if BuildOutcome(got.Status) == "failed" {
				Fail(fmt.Sprintf("%s: build %s ended %s: %s", step, id, got.Status, got.Error))
			}
			return BuildOutcome(got.Status) == "succeeded", "build status " + got.Status
		})).To(Succeed())
		return id, sourceID
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		core := os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the admin secret is read on core", CoreContextEnv)
		apiBase = strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the build's full log is read on the API's service, never over the internet", APIInternalURLEnv)
		var err error
		operator, err = AdminServiceSecret(ctx, HostKubectl, core)
		Expect(err).ToNot(HaveOccurred())
		registry, err = NewRegistryReader(ctx)
		Expect(err).ToNot(HaveOccurred(), "the journey reads the registry with the AWS credentials of the run")
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred())
		engine = NewEngine(env, jwt)
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed run still removes
		// what it created.
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if created {
			if err := engine.DeleteProject(cleanup, target.Name); err != nil {
				GinkgoWriter.Printf("cleanup: could not delete the project %s: %v\n", target.Name, err)
			}
		}
		cancel()
	})

	It("spec 1: the first build succeeds and exports its cache to the app's repository", func() {
		run := make([]byte, 4)
		_, err := rand.Read(run)
		Expect(err).ToNot(HaveOccurred())
		project := cacheReuseProjectPrefix + hex.EncodeToString(run)
		target, err = engine.EnsureProject(ctx, project)
		Expect(err).ToNot(HaveOccurred(), "spec 1: create the project %s", project)
		Expect(target.Reused).To(BeFalse(), "spec 1: the plan refused the project %s; the journey builds only in its own", project)
		created = true

		bundle, err := ProbeAppBundleWithIgnoredNote(target.Name, "first build")
		Expect(err).ToNot(HaveOccurred())
		var id string
		id, firstSource = build("spec 1", bundle, func(id string) {
			sbom := sbomAtRelease("spec 1", id)
			Expect(sbom.Status).To(Equal("pending"),
				"spec 1: the SBOM of build %s was %s as soon as its release was written; the build waited for it", id, sbom.Status)
			Expect(sbom.DownloadPath).To(BeEmpty(), "spec 1: a pending SBOM has a download path")
		})
		firstBuild = id

		built, err := engine.GetBuild(ctx, id)
		Expect(err).ToNot(HaveOccurred())
		repo, err = RepositoryOfImage(built.AppImage(ProbeApp))
		Expect(err).ToNot(HaveOccurred(), "spec 1: the image of build %s", id)
		images, err := ListRepository(ctx, registry, repo)
		Expect(err).ToNot(HaveOccurred(), "spec 1: list %s", repo)
		_, exported := ImageWithTag(images, naming.BuildCacheTag)
		Expect(exported).To(BeTrue(), "spec 1: %s holds no %s tag after build %s: %v", repo, naming.BuildCacheTag, id, images)
	})

	It("spec 2: a build of a new source with the same build context answers the build stage from the cache", func() {
		Expect(repo).ToNot(BeEmpty(), "spec 2 needs the build of spec 1")
		bundle, err := ProbeAppBundleWithIgnoredNote(target.Name, "second build")
		Expect(err).ToNot(HaveOccurred())
		id, source := build("spec 2", bundle, nil)
		Expect(source).ToNot(Equal(firstSource), "spec 2: the second source has the first one's id, so the API would reuse its image")

		lines, err := AdminBuildLog(ctx, env.HTTPClient, apiBase, operator, target.TenantID, id)
		Expect(err).ToNot(HaveOccurred(), "spec 2: the full log of build %s", id)
		steps := BuildKitSteps(lines)
		Expect(steps).ToNot(BeEmpty(), "spec 2: build %s ran no BuildKit step; the API reused an image instead of building", id)
		Expect(BuildKitCacheImports(lines)).To(ContainElement(HaveSuffix(repo+":"+naming.BuildCacheTag)),
			"spec 2: build %s did not import the cache of %s", id, repo)

		var buildStage, cached []string
		for _, step := range steps {
			if !strings.HasPrefix(step.Name, "[build ") || strings.Contains(step.Name, "] FROM ") {
				continue
			}
			buildStage = append(buildStage, step.Name)
			if step.Cached {
				cached = append(cached, step.Name)
			}
		}
		By(fmt.Sprintf("spec 2: build %s answered %d of the build stage's %d steps from the cache", id, len(cached), len(buildStage)))
		// The canonical Node Dockerfile's build stage is FROM, WORKDIR /app, COPY . ., the
		// install, then the optional build script: each of the three after FROM is named at
		// its position, so a cached build script cannot stand for the install.
		for position, want := range map[int]string{2: "] WORKDIR /app", 3: "] COPY . .", 4: "] RUN set -eu;"} {
			step, named := BuildStageStep(steps, position)
			Expect(named).To(BeTrue(), "spec 2: build %s names no step %d of the build stage: %q", id, position, buildStage)
			Expect(step.Name).To(ContainSubstring(want), "spec 2: step %d of the build stage is not the expected one", position)
			Expect(step.Cached).To(BeTrue(), "spec 2: build %s ran %q, which its context did not change", id, step.Name)
		}
		Expect(cached).To(Equal(buildStage), "spec 2: build %s ran build stage steps its context did not change", id)
	})

	It("spec 3: the SBOM of the first build becomes ready and downloads as a CycloneDX document", func() {
		Expect(firstBuild).ToNot(BeEmpty(), "spec 3 needs the build of spec 1")
		var ready AppSBOM
		Expect(WaitFor(ctx, "spec 3: the SBOM of build "+firstBuild+" is ready", sbomReadyTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			sboms, err := engine.BuildSBOMs(ctx, firstBuild)
			if err != nil {
				return false, err.Error()
			}
			got, ok := SBOMOfApp(sboms, ProbeApp)
			if !ok {
				return false, fmt.Sprintf("no SBOM for %s: %+v", ProbeApp, sboms)
			}
			if got.Status == "failed" {
				Fail(fmt.Sprintf("spec 3: the SBOM of build %s failed: %s", firstBuild, got.Failure))
			}
			ready = got
			return got.Status == "ready", "sbom_status " + got.Status
		})).To(Succeed())
		Expect(ready.Format).To(Equal("cyclonedx-json"))
		Expect(ready.ComponentCount).To(BeNumerically(">", 0), "spec 3: the SBOM of build %s lists no component", firstBuild)
		Expect(ready.DownloadPath).ToNot(BeEmpty(), "spec 3: a ready SBOM has no download path")

		bom, err := engine.DownloadSBOM(ctx, ready.DownloadPath)
		Expect(err).ToNot(HaveOccurred(), "spec 3: download %s", ready.DownloadPath)
		Expect(bom.BOMFormat).To(Equal("CycloneDX"))
		Expect(bom.Components).To(HaveLen(ready.ComponentCount),
			"spec 3: the downloaded SBOM of build %s has %d components, the API reports %d", firstBuild, len(bom.Components), ready.ComponentCount)
	})
})
