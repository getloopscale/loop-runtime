// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// J-09 Project Connect: `sample` connected to the fixture repository through the staging
// GitHub App, and a push to its branch deployed (sample_project.go).
//
// The App's installation is bound to the validation tenant by infra/validate/validate.sh,
// which writes the row the claim writes: the claim needs a GitHub user authorizing the
// App in a browser, and is checked by hand.

package dogfood

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("J-09 Project Connect", Label("live", "dogfood", "j09"), func() {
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

	Context("Scenario A — connected project is reachable", func() {
		It("GET /engine/api/v1/projects/sample/connect names the fixture, its branch and auto deploy", func() {
			conn, err := s.engine.Connection(ctx, SampleProject)
			Expect(err).ToNot(HaveOccurred())
			Expect(conn.Connected).To(BeTrue())
			Expect(conn.Repo).To(Equal(s.fixture.Repo))
			Expect(conn.Branch).To(Equal(SampleBranch))
			Expect(conn.AutoDeploy).To(BeTrue())
			Expect(conn.InstallationID).ToNot(BeZero())
		})
	})

	Context("Scenario B — a push to the connected branch deploys it", func() {
		It("a commit pushed to main is built from GitHub, becomes the active release and serves", func() {
			marker := fmt.Sprintf("j09-%d", time.Now().UnixNano())
			sha, err := PushFixtureCommit(ctx, s.fixture, SampleBranch, marker)
			Expect(err).ToNot(HaveOccurred(), "push to the fixture with the deploy key")

			build, err := s.engine.WaitForCommitLive(ctx, SampleProject, sha, sampleDeployBudget)
			Expect(err).ToNot(HaveOccurred(), "the push of %s deploys sample", shortSHA(sha))
			Expect(BuildOutcome(build.Status)).To(Equal("succeeded"))

			status, err := s.engine.Status(ctx, SampleProject, ProbeEnvironment)
			Expect(err).ToNot(HaveOccurred())
			Expect(status.URL).ToNot(BeEmpty(), "the live release has a URL")
			Expect(WaitFor(ctx, "the pushed release answers /health", 2*time.Minute, 5*time.Second, func(ctx context.Context) (bool, string) {
				code, err := CallApp(ctx, s.env.HTTPClient, status.URL, "/health")
				if err != nil {
					return false, err.Error()
				}
				return code == http.StatusOK, fmt.Sprintf("HTTP %d", code)
			})).To(Succeed())
		})
	})

	// #1375: the descriptor is read under one schema. A quoted port used to become 0
	// and the app was served on 3000 without a word; now the API names the field and
	// links nothing.
	Context("Scenario C — a branch whose descriptor the platform would read differently is refused", func() {
		It("POST /connect on a branch with port: \"3000\" answers 400 naming the field and keeps the link", func() {
			branch := fmt.Sprintf("j09-invalid-descriptor-%d", time.Now().UnixNano())
			_, err := PushFixtureBranch(ctx, s.fixture, SampleBranch, branch, map[string]string{
				"loopscale.yaml": "project: sample\napps:\n  app:\n    path: .\n    port: \"3000\"\n    runtime: node\n    start: node server.js\n",
			})
			Expect(err).ToNot(HaveOccurred(), "push a branch to the fixture with the deploy key")
			DeferCleanup(func(ctx context.Context) {
				Expect(DeleteFixtureBranch(ctx, s.fixture, branch)).To(Succeed())
			})

			before, err := s.engine.Connection(ctx, SampleProject)
			Expect(err).ToNot(HaveOccurred())
			err = s.engine.Connect(ctx, SampleProject, s.fixture, before.InstallationID, branch)
			var refusal *EngineRefusal
			Expect(errors.As(err, &refusal)).To(BeTrue(), "connecting a branch with an invalid descriptor is refused: %v", err)
			Expect(refusal.Status).To(Equal(http.StatusBadRequest))
			var answer struct{ Code, Message string }
			Expect(json.Unmarshal([]byte(refusal.Body), &answer)).To(Succeed())
			Expect(answer.Code).To(Equal("INVALID_DEPLOY_DESCRIPTOR"))
			Expect(answer.Message).To(ContainSubstring(`apps.app.port: expected integer, got string "3000"`))

			after, err := s.engine.Connection(ctx, SampleProject)
			Expect(err).ToNot(HaveOccurred())
			Expect(after.Branch).To(Equal(SampleBranch), "the refused connect left the link on %s", SampleBranch)
		})
	})
})
