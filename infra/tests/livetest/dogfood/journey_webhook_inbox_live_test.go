// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Webhook inbox: GitHub's deliveries to the platform are recorded in a durable inbox and
// processed by the API's webhook workers (#879). On the `sample` project and its fixture
// repository (sample_project.go):
//
//   - a commit pushed to main is delivered by GitHub, recorded, built and live, over
//     the commit that was live before it;
//   - then a delivery of a push of that older commit, signed as the
//     environment's GitHub App signs it, is answered and builds nothing: the worker reads
//     the branch head first, as it does for a delivery GitHub sends out of order or for a
//     retry that comes after the branch moved;
//   - the same delivery sent again, as GitHub's redelivery sends it, is answered as a
//     duplicate and not processed again.
//
// The older delivery is the journey's own: GitHub has no way to send one out of order on
// request. It goes to the public webhook route a GitHub delivery takes, with the App's
// webhook secret (LOOP_RUNTIME_DOGFOOD_GITHUB_APP_FILE). What the worker did is read from
// the API's log on the core cluster (LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT).
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=webhook-inbox
package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// inboxQuietWindow is how long the journey watches for a build that must not come: a
// worker polls every second, and a push that is built has its build listed seconds after
// its source is packed.
const inboxQuietWindow = 90 * time.Second

var _ = Describe("Webhook inbox", Label("live", "dogfood", "webhook-inbox"), Ordered, func() {
	var (
		ctx            context.Context
		cancel         context.CancelFunc
		s              sampleJourney
		secret         string
		older, newer   string
		newerBuild     string
		lateDelivery   string
		lateBody       []byte
		olderBuildsNow int
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 2*sampleDeployBudget+10*time.Minute)
		s = startSampleJourney(ctx)
		var err error
		secret, err = LoadGitHubWebhookSecret()
		Expect(err).ToNot(HaveOccurred(), "the webhook secret of the environment's GitHub App")
	})

	AfterAll(func() { cancel() })

	buildsOf := func(sha string) int {
		builds, _, err := s.engine.Builds(ctx, SampleProject, ProbeEnvironment, 50)
		Expect(err).ToNot(HaveOccurred())
		n := 0
		for _, b := range builds {
			if b.CommitSHA == sha {
				n++
			}
		}
		return n
	}

	It("a commit pushed to main is delivered by GitHub and replaces the live one", func() {
		// The commit live now is the older one: startSampleJourney left a release live.
		status, err := s.engine.Status(ctx, SampleProject, ProbeEnvironment)
		Expect(err).ToNot(HaveOccurred())
		Expect(status.ActiveRelease).ToNot(BeNil(), "sample has a live release")
		builds, _, err := s.engine.Builds(ctx, SampleProject, ProbeEnvironment, 50)
		Expect(err).ToNot(HaveOccurred())
		for _, b := range builds {
			if b.BuildID == status.ActiveRelease.BuildID {
				older = b.CommitSHA
			}
		}
		Expect(older).To(MatchRegexp(`^[0-9a-f]{40}$`), "the live release was built from a commit of the fixture")

		newer, err = PushFixtureCommit(ctx, s.fixture, SampleBranch, fmt.Sprintf("inbox-%d", time.Now().UnixNano()))
		Expect(err).ToNot(HaveOccurred(), "push to the fixture with the deploy key")
		build, err := s.engine.WaitForCommitLive(ctx, SampleProject, newer, sampleDeployBudget)
		Expect(err).ToNot(HaveOccurred(), "the push of %s deploys sample", shortSHA(newer))
		Expect(BuildOutcome(build.Status)).To(Equal("succeeded"))
		newerBuild = build.BuildID
	})

	It("a delivery of the older push that comes after the newer one builds nothing", func() {
		olderBuildsNow = buildsOf(older)
		Expect(olderBuildsNow).To(BeNumerically(">=", 1), "the older push was built once")
		var err error
		lateBody, err = GitHubPush{Repo: s.fixture.Repo, Branch: SampleBranch, Before: older, After: older, InstallationID: s.conn.InstallationID}.Body()
		Expect(err).ToNot(HaveOccurred())
		lateDelivery = fmt.Sprintf("validate-inbox-%d", time.Now().UnixNano())
		sentAt := time.Now()

		answer, err := DeliverGitHubEvent(ctx, s.env.HTTPClient, s.env.AppBaseURL, "push", lateDelivery, lateBody, secret)
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.Status).To(Equal(http.StatusOK), "the delivery is recorded: %s", answer.Body)
		Expect(answer.Body).ToNot(ContainSubstring("duplicate"), "a delivery id never sent before")

		// The worker reads the branch head, finds the newer commit and builds nothing.
		Expect(WaitFor(ctx, "the worker skips the older commit", inboxQuietWindow, 5*time.Second, func(ctx context.Context) (bool, string) {
			lines, err := APILogLines(ctx, time.Since(sentAt)+time.Minute, "the branch moved on since this push", `"sha":"`+older+`"`)
			if err != nil {
				return false, err.Error()
			}
			return len(lines) > 0, fmt.Sprintf("%d log lines", len(lines))
		})).To(Succeed())
		Consistently(func() int { return buildsOf(older) }).WithContext(ctx).WithTimeout(inboxQuietWindow).WithPolling(10*time.Second).
			Should(Equal(olderBuildsNow), "no build of %s after %s is live", shortSHA(older), shortSHA(newer))
		status, err := s.engine.Status(ctx, SampleProject, ProbeEnvironment)
		Expect(err).ToNot(HaveOccurred())
		Expect(status.ActiveRelease).ToNot(BeNil(), "sample has a live release")
		Expect(status.ActiveRelease.BuildID).To(Equal(newerBuild), "the newer commit stays live")
	})

	It("the same delivery sent again is answered as a duplicate and not processed again", func() {
		sentAt := time.Now()
		answer, err := DeliverGitHubEvent(ctx, s.env.HTTPClient, s.env.AppBaseURL, "push", lateDelivery, lateBody, secret)
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.Status).To(Equal(http.StatusOK))
		Expect(answer.Body).To(ContainSubstring(`"duplicate":true`))

		time.Sleep(15 * time.Second) // more than a dozen polls of the workers
		lines, err := APILogLines(ctx, time.Since(sentAt)+5*time.Second, "auto-deploy: starting", `"sha":"`+older+`"`)
		Expect(err).ToNot(HaveOccurred())
		Expect(lines).To(BeEmpty(), "the redelivered push of %s started no deploy:\n%s", shortSHA(older), strings.Join(lines, "\n"))
		Expect(buildsOf(older)).To(Equal(olderBuildsNow))
	})
})
