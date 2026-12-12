// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-08 Project Detail Overview of `sample`, the fixture repository the staging GitHub
// App deploys (sample_project.go).

package dogfood

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("J-08 Project Detail Overview", Label("live", "dogfood", "j08"), func() {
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

	Context("Scenario A — REST detail", func() {
		It("GET /engine/api/v1/projects/sample returns 200 with a body", func() {
			status, body, err := CurlJSON(ctx, s.env, "GET",
				s.env.CloudBaseURL+"/engine/api/v1/projects/sample", s.jwt, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(200))
			Expect(body).ToNot(BeNil())
		})
	})

	Context("Scenario B — preflight health", func() {
		It("cloud /health/deep stays 200 throughout", func() {
			Expect(HealthcheckCloud(ctx, s.env)).To(Succeed())
		})
	})
})
