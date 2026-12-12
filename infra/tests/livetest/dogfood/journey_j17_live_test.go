// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-17 Deployments + Realtime Logs of `sample`, the fixture repository the staging
// GitHub App deploys (sample_project.go): the list of builds, the event stream of a
// build, and its log with the ::loop-runtime:: phase markers the pipeline writes.
//
// A build of a commit an earlier build already built reuses that build's signed image
// and runs no install or image step, so Scenario C reads the log of a build that built
// its image, not whichever build the live release came from (#474).

package dogfood

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// samplePhases are the phase groups the pipeline marks in the log of a build from a
// repository: it clones the commit, installs the dependencies and builds the image.
var samplePhases = []string{"clone", "install", "build"}

var _ = Describe("J-17 Deployments + Realtime Logs", Label("live", "dogfood", "j17"), func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		s      sampleJourney
		latest BuildSummary
	)

	BeforeEach(func() {
		// Room for the first deploy of sample and for Scenario C's own deploy.
		ctx, cancel = context.WithTimeout(context.Background(), 2*sampleDeployBudget+5*time.Minute)
		s = startSampleJourney(ctx)
		status, err := s.engine.Status(ctx, SampleProject, ProbeEnvironment)
		Expect(err).ToNot(HaveOccurred())
		Expect(status.ActiveRelease).ToNot(BeNil())
		latest = BuildSummary{BuildID: status.ActiveRelease.BuildID}
	})

	AfterEach(func() {
		cancel()
	})

	Context("Scenario A — REST list + filter forwarding", func() {
		It("GET /engine/api/v1/projects/sample/builds returns 200 with total > 0", func() {
			status, body, err := CurlJSON(ctx, s.env, "GET",
				s.env.CloudBaseURL+"/engine/api/v1/projects/sample/builds?env=production", s.jwt, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(200))
			Expect(body).To(HaveKey("builds"))
			Expect(body["total"]).To(BeNumerically(">", 0))
		})
	})

	Context("Scenario B — SSE stream of a build", func() {
		It("GET /engine/api/v1/builds/{id}/stream is an event stream that replays the build's events", func() {
			streamCtx, cancelStream := context.WithTimeout(ctx, 30*time.Second)
			defer cancelStream()
			contentType, names, err := s.engine.StreamEventNames(streamCtx, "/api/v1/builds/"+url.PathEscape(latest.BuildID)+"/stream", 50)
			Expect(err).ToNot(HaveOccurred())
			Expect(contentType).To(HavePrefix("text/event-stream"))
			Expect(names).ToNot(BeEmpty(), "the stream of a finished build replays its events")
			Expect(names).To(ContainElement("build.succeeded"), "the live release's build succeeded; events %v", names)
		})
	})

	Context("Scenario C — build log phase markers", func() {
		It("the log of a build that built its image shows its clone, install and build phases", func() {
			builds, _, err := s.engine.Builds(ctx, SampleProject, ProbeEnvironment, 20)
			Expect(err).ToNot(HaveOccurred())
			built, ok := NewestBuildThatBuiltItsImage(builds)
			if !ok {
				// Every listed build reused an image: a new commit is the build that
				// builds one.
				sha, err := PushFixtureCommit(ctx, s.fixture, SampleBranch, fmt.Sprintf("j17-%d", time.Now().UnixNano()))
				Expect(err).ToNot(HaveOccurred(), "push to the fixture with the deploy key")
				built, err = s.engine.WaitForCommitLive(ctx, SampleProject, sha, sampleDeployBudget)
				Expect(err).ToNot(HaveOccurred(), "the push of %s deploys sample", shortSHA(sha))
				Expect(builtEveryImage(built)).To(BeTrue(), "the build of a new commit %s built its image; apps %+v", shortSHA(sha), built.Apps)
			}
			lines, err := s.engine.BuildLog(ctx, built.BuildID)
			Expect(err).ToNot(HaveOccurred())
			Expect(lines).ToNot(BeEmpty(), "a build from GitHub has a log")
			phases := map[string]bool{}
			for _, line := range lines {
				if _, rest, ok := strings.Cut(line.Content, "::loop-runtime:: phase="); ok {
					phases[strings.Fields(rest)[0]] = true
				}
			}
			for _, phase := range samplePhases {
				Expect(phases).To(HaveKey(phase), "phases in the log of %s: %v", built.BuildID, phases)
			}
		})
	})

	Context("Scenario D — preflight health", func() {
		It("cloud /health/deep stays 200 throughout", func() {
			Expect(HealthcheckCloud(ctx, s.env)).To(Succeed())
		})
	})
})
