// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-21 Readiness Score of `sample`, the fixture repository the staging GitHub App
// deploys (sample_project.go).
//
// The console computes the score itself from five API reads
// (dashboard/src/hooks/projects/use-readiness-signals.ts in getloopscale/loop-console,
// whose unit tests cover the tristate math). This journey checks those reads: each
// answers for sample, and each signal they feed is measurable, so the score of a
// connected and deployed project does not drop signals to Unknown.

package dogfood

import (
	"context"
	"fmt"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// replicasReadyBudget bounds the wait for the readiness poller. A deploy measured on
// 2026-12-11 had no replicas_ready three minutes after its release went live.
const replicasReadyBudget = 10 * time.Minute

var _ = Describe("J-21 Readiness Score", Label("live", "dogfood", "j21"), func() {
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

	get := func(path string) map[string]any {
		status, body, err := CurlJSON(ctx, s.env, "GET", s.env.CloudBaseURL+"/engine"+path, s.jwt, nil)
		Expect(err).ToNot(HaveOccurred(), "GET %s", path)
		Expect(status).To(Equal(200), "GET %s", path)
		return body
	}

	Context("Scenario A — status feeds the readiness signals", func() {
		It("GET /engine/api/v1/projects/sample/status returns 200 (source of the 8 signals)", func() {
			get("/api/v1/projects/sample/status")
		})
	})

	Context("Scenario B — every source of the score answers, with the signals measurable", func() {
		It("projects, status, connection, secrets and domains answer for sample", func() {
			projects := get("/api/v1/projects")
			Expect(projects["projects"]).To(ContainElement(HaveKeyWithValue("name", SampleProject)))

			// The API fills replicas_ready from a readiness poller, minutes after a deploy
			// (#137); until then the console shows the replicas signal as not measured.
			var status map[string]any
			Expect(WaitFor(ctx, "replicas_ready on sample's status", replicasReadyBudget, 10*time.Second, func(context.Context) (bool, string) {
				status = get("/api/v1/projects/sample/status")
				ready, ok := status["replicas_ready"].(float64)
				return ok && ready >= 1, fmt.Sprintf("replicas_ready is %v", status["replicas_ready"])
			})).To(Succeed(), "the 2+ replicas signal reads replicas_ready")
			Expect(status).To(HaveKey("replicas_desired"), "the autoscaling signal reads replicas_desired")

			connection := get("/api/v1/projects/sample/connect")
			Expect(connection).To(HaveKeyWithValue("connected", true), "the repository signal passes for a connected project")

			secrets := get("/api/v1/secrets?" + url.Values{"project": {SampleProject}, "env": {ProbeEnvironment}}.Encode())
			Expect(secrets).To(HaveKey("secrets"))

			domains := get("/api/v1/domains?" + url.Values{"project": {SampleProject}}.Encode())
			Expect(domains).ToNot(BeNil())
		})
	})
})
