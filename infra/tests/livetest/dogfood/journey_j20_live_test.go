// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-20 Scale of `sample`, the fixture repository the staging GitHub App deploys
// (sample_project.go). Scaling within the plan is the app lifecycle journey's step 3;
// this one asks for more replicas than any plan allows.

package dogfood

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// overPlanReplicas is one above the replica cap of the largest self-serve plan (Team, 10;
// Starter has 2 and Pro, which the validation tenant is on, 5), so the request is
// refused whichever of them VALIDATE_PLAN names.
const overPlanReplicas = 11

var _ = Describe("J-20 Scale", Label("live", "dogfood", "j20"), func() {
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

	Context("Scenario A — status reflects scale config", func() {
		It("GET /engine/api/v1/projects/sample/status returns 200", func() {
			status, _, err := CurlJSON(ctx, s.env, "GET",
				s.env.CloudBaseURL+"/engine/api/v1/projects/sample/status", s.jwt, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(200))
		})
	})

	Context("Scenario B — plan-cap enforcement", func() {
		It("scaling beyond the plan cap is refused with 402, naming the limit, and changes nothing", func() {
			before, err := s.engine.Status(ctx, SampleProject, ProbeEnvironment)
			Expect(err).ToNot(HaveOccurred())

			err = s.engine.Scale(ctx, SampleProject, ProbeEnvironment, SampleApp, overPlanReplicas)
			Expect(err).To(HaveOccurred(), "%d replicas is above the cap of every self-serve plan", overPlanReplicas)
			Expect(err.Error()).To(ContainSubstring("HTTP 402"))
			Expect(err.Error()).To(MatchRegexp(`(?i)upgrade`), "a plan refusal says how to lift the limit")

			after, err := s.engine.Status(ctx, SampleProject, ProbeEnvironment)
			Expect(err).ToNot(HaveOccurred())
			Expect(after.ActiveRelease).ToNot(BeNil())
			Expect(after.ActiveRelease.ID).To(Equal(before.ActiveRelease.ID), "a refused scale starts no release")
		})
	})
})
