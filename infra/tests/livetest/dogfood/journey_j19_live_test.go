// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-19 Runtime Logs Streaming of `sample`, the fixture repository the staging GitHub
// App deploys (sample_project.go).

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("J-19 Runtime Logs Streaming", Label("live", "dogfood", "j19"), func() {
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

	Context("Scenario A — runtime logs stream endpoint reachable", func() {
		It("authenticated builds query succeeds before subscribing to the log stream", func() {
			status, _, err := CurlJSON(ctx, s.env, "GET",
				s.env.CloudBaseURL+"/engine/api/v1/projects/sample/builds", s.jwt, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(200))
		})
	})

	Context("Scenario B — a request to the app arrives on the log stream", func() {
		It("GET /engine/api/v1/projects/sample/logs/stream carries the line of a marked request", func() {
			status, err := s.engine.Status(ctx, SampleProject, ProbeEnvironment)
			Expect(err).ToNot(HaveOccurred())
			Expect(status.URL).ToNot(BeEmpty())
			marker := fmt.Sprintf("j19-%d", time.Now().UnixNano())
			sent := time.Now()
			code, err := CallApp(ctx, s.env.HTTPClient, status.URL, "/health?marker="+marker)
			Expect(err).ToNot(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK))

			last := "the stream was not opened"
			Expect(WaitFor(ctx, "the line with "+marker+" on the log stream", 2*time.Minute, 2*time.Second, func(ctx context.Context) (bool, string) {
				streamCtx, cancelStream := context.WithTimeout(ctx, 20*time.Second)
				defer cancelStream()
				found, err := s.engine.LogStreamHas(streamCtx, SampleProject, ProbeEnvironment, LogStreamLookback(sent, time.Now()), marker)
				if err != nil {
					last = err.Error()
				} else if !found {
					last = "the stream answered 200 without the line"
				}
				return found, last
			})).To(Succeed())
		})
	})
})
