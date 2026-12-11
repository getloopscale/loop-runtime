// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-23 Previews per-PR of `sample`, the fixture repository the staging GitHub App
// deploys (sample_project.go). The fixture keeps one pull request open
// ($LOOP_RUNTIME_DOGFOOD_FIXTURE_PREVIEW_PR); a push to its branch makes GitHub send a
// pull_request synchronize delivery, and the API builds the new head as that pull
// request's preview.

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("J-23 Previews per-PR", Label("live", "dogfood", "j23"), func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		s      sampleJourney
	)

	BeforeEach(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 2*sampleDeployBudget+5*time.Minute)
		s = startSampleJourney(ctx)
	})

	AfterEach(func() { cancel() })

	Context("Scenario A — REST list", func() {
		It("GET /engine/api/v1/projects/sample/previews returns 200", func() {
			status, _, err := CurlJSON(ctx, s.env, "GET",
				s.env.CloudBaseURL+"/engine/api/v1/projects/sample/previews", s.jwt, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(200))
		})
	})

	Context("Scenario B — a push to the pull request's branch updates its preview", func() {
		It("the new head is built as the preview of the pull request and served over TLS", func() {
			marker := fmt.Sprintf("j23-%d", time.Now().UnixNano())
			sha, err := PushFixtureCommit(ctx, s.fixture, s.fixture.PreviewBranch, marker)
			Expect(err).ToNot(HaveOccurred(), "push to the pull request's branch")

			var preview Preview
			Expect(WaitFor(ctx, "the preview of "+shortSHA(sha), sampleDeployBudget, 10*time.Second, func(ctx context.Context) (bool, string) {
				previews, err := s.engine.Previews(ctx, SampleProject)
				if err != nil {
					return false, err.Error()
				}
				for _, p := range previews {
					if p.PRNumber != s.fixture.PreviewPR {
						continue
					}
					preview = p
					switch {
					case p.CommitSHA != sha:
						return false, fmt.Sprintf("the preview is at %s", shortSHA(p.CommitSHA))
					case p.Status == "failed":
						return true, ""
					case p.Status != "active":
						return false, "the preview is " + p.Status
					}
					return true, ""
				}
				return false, fmt.Sprintf("no preview of pull request #%d", s.fixture.PreviewPR)
			})).To(Succeed())
			Expect(preview.Status).To(Equal("active"), "preview %s of %s", preview.ID, shortSHA(sha))
			Expect(preview.URL).To(HavePrefix("https://"))

			Expect(WaitFor(ctx, "the preview answers /health over TLS", 3*time.Minute, 5*time.Second, func(ctx context.Context) (bool, string) {
				code, err := CallApp(ctx, s.env.HTTPClient, preview.URL, "/health")
				if err != nil {
					return false, err.Error()
				}
				return code == http.StatusOK, fmt.Sprintf("HTTP %d", code)
			})).To(Succeed())
		})
	})
})
