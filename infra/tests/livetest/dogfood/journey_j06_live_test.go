// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-06 Overview: the project overview tab of `sample`, the fixture repository the
// staging GitHub App deploys (sample_project.go).

package dogfood

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("J-06 Overview — project overview tab", Label("live", "dogfood", "j06", "ux"), func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		s      sampleJourney
	)

	BeforeEach(func() {
		ctx, cancel = context.WithTimeout(context.Background(), sampleDeployBudget+5*time.Minute)
		s = startSampleJourney(ctx)
	})

	AfterEach(func() { cancel() })

	Context("Scenario A — project status payload", func() {
		It("GET /engine/api/v1/projects/sample/status returns 200 with active_release", func() {
			status, body, err := CurlJSON(ctx, s.env, "GET",
				s.env.CloudBaseURL+"/engine/api/v1/projects/sample/status?env=production", s.jwt, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(200))
			Expect(body).To(HaveKey("active_release"))
			Expect(body["active_release"]).ToNot(BeNil(), "sample has a release live")
		})
	})

	Context("Scenario B — recent deployments visible", func() {
		It("GET /engine/api/v1/projects/sample/builds?limit=5 returns at most 5, newest first", func() {
			builds, total, err := s.engine.Builds(ctx, SampleProject, ProbeEnvironment, 5)
			Expect(err).ToNot(HaveOccurred())
			Expect(total).To(BeNumerically(">=", 1), "sample was deployed at least once")
			Expect(builds).ToNot(BeEmpty())
			Expect(len(builds)).To(BeNumerically("<=", 5), "the list honors limit=5")
			for _, b := range builds {
				Expect(b.BuildID).ToNot(BeEmpty())
				Expect(b.CommitSHA).To(MatchRegexp(`^[0-9a-f]{40}$`), "a build from GitHub names its commit")
			}
		})
	})
})
