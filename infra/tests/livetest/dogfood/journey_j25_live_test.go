// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-25 Live URL Discoverability of `sample`, the fixture repository the staging GitHub
// App deploys (sample_project.go). The console shows the live URL from the status of a
// project with an active production release (#119).

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("J-25 Live URL Discoverability", Label("live", "dogfood", "j25"), func() {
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

	Context("Scenario A — status surfaces the live URL", func() {
		It("GET /engine/api/v1/projects/sample/status returns 200 (source of the LIVE badge/URL)", func() {
			status, _, err := CurlJSON(ctx, s.env, "GET",
				s.env.CloudBaseURL+"/engine/api/v1/projects/sample/status", s.jwt, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(200))
		})
	})

	Context("Scenario B — the live URL belongs to a real production deploy (#119)", func() {
		It("sample's status names an active release and a URL that serves it", func() {
			status, err := s.engine.Status(ctx, SampleProject, ProbeEnvironment)
			Expect(err).ToNot(HaveOccurred())
			Expect(status.ActiveRelease).ToNot(BeNil(), "sample has a production deploy")
			Expect(status.URL).To(HavePrefix("https://"), "the live URL is served over TLS")
			code, err := CallApp(ctx, s.env.HTTPClient, status.URL, "/health")
			Expect(err).ToNot(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK), fmt.Sprintf("GET %s/health", status.URL))
		})
	})
})
