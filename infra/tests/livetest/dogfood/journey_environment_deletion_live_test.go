// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Environment deletion: an environment the cell operator delivers on cell-1 is emptied, deleted
// and its tenant deleted, and the cell keeps nothing of it.
//
// The journey signs up a new account, creates a project, pins the account's team to cell-1
// through the admin route (the same pin as the every-cell journey; the team is the journey's
// own, so no existing tenant is ever moved) and deploys the probe app there. It then:
//
//  1. removes the environment's only app, and the API reports the environment Empty;
//  2. deletes the environment and follows the deletion until the API reports it done;
//  3. finds on cell-1 none of the namespaces the environment had before the deletion, and no
//     object of any listable type that carries the environment's labels;
//  4. finds the environment's pointer removed in the API;
//  5. finds exactly one environment.deleted event for the environment;
//  6. deletes the team.
//
// The labels come from the environment's namespace on cell-1, read before the deletion, so the
// journey never guesses what the cell writes. The selector has the environment label and the
// tenant label: on the GitOps path the environment label holds the environment's name, which
// other tenants of the cell share.
//
// Steps 1, 4 and 5, and the end of step 6, call openQuestion: the API has no route that removes
// an app or reads the environment's delivery state, no read of platform events, and no
// observable end of a team's deletion, yet. Each says what is missing. The journey stays out of
// JOURNEYS until they exist.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=environment-deletion
package dogfood

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// environmentDeletionProject is the account's one project.
	environmentDeletionProject = "environment-deletion"
	// environmentDeletionCell is the cell whose environments the cell operator delivers.
	environmentDeletionCell = "cell-1"
	// environmentDeletionBudget bounds the whole journey: one first build and release, one
	// deletion that waits for the cell's confirmation, and the team's deletion.
	environmentDeletionBudget = 25 * time.Minute
	// environmentDeletionTimeout bounds the wait for the API to report the deletion done. The
	// API reports it only after the cell confirmed the namespaces absent (plan section 6.4).
	environmentDeletionTimeout = 10 * time.Minute
	// cleanupTimeout bounds the clean-up after the journey, on a context of its own.
	cleanupTimeout = 3 * time.Minute
)

// openQuestion fails the step that needs what the API does not offer yet.
func openQuestion(question string) {
	Fail("not built yet: " + question)
}

var _ = Describe("Environment deletion on the cell operator", Label("live", "dogfood", "environment-deletion"), Ordered, func() {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		env        Env
		core       string
		apiBase    string
		operator   string
		identityID string
		engine     *Engine
		tenantID   string
		namespace  string
		selector   string
		namespaces []string
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), environmentDeletionBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
		core = os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the admin secret and the Tenant are read on core", CoreContextEnv)
		apiBase = strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)
		Expect(CellContexts()).To(ContainElement(environmentDeletionCell), "the run has no kubectl context for %s", environmentDeletionCell)
		var err error
		operator, err = AdminServiceSecret(ctx, HostKubectl, core)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed journey still
		// removes what it created. A step that already deleted something finds it gone.
		cleanup, stop := context.WithTimeout(context.Background(), cleanupTimeout)
		defer stop()
		var failures []error
		if engine != nil {
			if err := engine.DeleteProject(cleanup, environmentDeletionProject); err != nil {
				failures = append(failures, fmt.Errorf("delete the project %s: %w", environmentDeletionProject, err))
			}
			if tenantID != "" {
				if err := engine.DeleteTenant(cleanup, tenantID); err != nil {
					failures = append(failures, fmt.Errorf("ask for the deletion of team %s: %w", tenantID, err))
				}
			}
		}
		if identityID != "" {
			if err := DeleteIdentity(cleanup, env.HTTPClient, KratosAdminURL(), identityID); err != nil {
				failures = append(failures, fmt.Errorf("delete the identity %s: %w", identityID, err))
			}
		}
		if cancel != nil {
			cancel()
		}
		Expect(errors.Join(failures...)).ToNot(HaveOccurred(), "the clean-up after the journey")
	})

	It("deploys the probe app on a team of its own pinned to cell-1", func() {
		email := SinkAddress("env-deletion", time.Now())
		password, err := NewPassword()
		Expect(err).ToNot(HaveOccurred())
		browser, answer, err := SignUp(ctx, env, email, password)
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.Status).To(Equal(http.StatusOK), "sign up: %s", truncate(string(answer.Body), 300))
		identityID, err = browser.IdentityID(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		exchanged, err := browser.ExchangeSession(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		token, _ := exchanged.JSON()["access_token"].(string)
		Expect(exchanged.Status == http.StatusOK && token != "").To(BeTrue(), "the session was not exchanged for a token (HTTP %d)", exchanged.Status)
		engine = NewEngine(env, token)

		tenantID, err = engine.CreateProject(ctx, environmentDeletionProject)
		Expect(err).ToNot(HaveOccurred())
		pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, environmentDeletionCell)
		Expect(err).ToNot(HaveOccurred())
		Expect(pinned.NewCell).To(Equal(environmentDeletionCell))
		placed, err := TenantCell(ctx, HostKubectl, core, tenantID)
		Expect(err).ToNot(HaveOccurred())
		Expect(placed).To(Equal(environmentDeletionCell), "the Tenant %s after the pin", tenantID)

		manifest, err := ProbeAppManifest(environmentDeletionProject)
		Expect(err).ToNot(HaveOccurred())
		bundle, err := ProbeAppBundle(environmentDeletionProject)
		Expect(err).ToNot(HaveOccurred())
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		Expect(err).ToNot(HaveOccurred())
		buildID, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": environmentDeletionProject, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
			}},
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(WaitFor(ctx, "the release of build "+buildID+" is ACTIVE and serves /health", releaseTimeout+buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, environmentDeletionProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			release := status.ActiveRelease
			if release == nil || release.BuildID != buildID || !strings.EqualFold(release.Status, "ACTIVE") || status.URL == "" {
				return false, fmt.Sprintf("active release %+v", release)
			}
			code, err := CallApp(ctx, env.HTTPClient, status.URL, "/health")
			if err != nil {
				return false, err.Error()
			}
			return code == http.StatusOK, fmt.Sprintf("GET %s/health: HTTP %d", status.URL, code)
		})).To(Succeed())

		// The cell operator delivered it: an EnvironmentRelease is in the namespace. On the
		// GitOps path there is none, and the deletion below would prove nothing about the
		// operator's.
		namespace = TenantNamespace(tenantID, environmentDeletionProject, ProbeEnvironment)
		releases, err := HostKubectl(ctx, "--context", environmentDeletionCell, "-n", namespace, "get",
			"environmentreleases.runtime.getloopscale.com", "-o", "name")
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.TrimSpace(releases)).ToNot(BeEmpty(), "no EnvironmentRelease in %s on %s: the environment is not delivered by the cell operator", namespace, environmentDeletionCell)

		selector, err = EnvironmentSelector(ctx, HostKubectl, environmentDeletionCell, namespace)
		Expect(err).ToNot(HaveOccurred())
		namespaces, err = EnvironmentNamespaces(ctx, HostKubectl, environmentDeletionCell, selector)
		Expect(err).ToNot(HaveOccurred())
		Expect(namespaces).To(ContainElement(namespace), "the namespaces of %s on %s", selector, environmentDeletionCell)
		By(fmt.Sprintf("the environment's namespaces on %s: %s", environmentDeletionCell, strings.Join(namespaces, ", ")))
	})

	It("leaves the environment Empty once its only app is removed", func() {
		openQuestion("the API has no route that removes an app from an environment (a build needs at least one app, " +
			"api/internal/builds/buildshttp/builds.go) and no read of the environment's delivery state that says Empty")
	})

	It("deletes the environment and the cell keeps nothing of it", func() {
		Expect(engine.DeleteEnvironment(ctx, environmentDeletionProject, ProbeEnvironment)).To(Succeed())

		// The API reports the deletion done only after the cell confirmed the absence, so the
		// cell is read once, with no wait: anything left now is left for good.
		left, err := NamespacesLeft(ctx, HostKubectl, environmentDeletionCell, namespaces)
		Expect(err).ToNot(HaveOccurred())
		Expect(left).To(BeEmpty(), "namespaces of the deleted environment still on %s", environmentDeletionCell)
		objects, err := LabelledObjects(ctx, HostKubectl, environmentDeletionCell, selector)
		Expect(err).ToNot(HaveOccurred())
		Expect(objects).To(BeEmpty(), "objects with %s still on %s", selector, environmentDeletionCell)
	})

	It("removes the environment's pointer", func() {
		openQuestion("the API offers no read of the environment's delivery pointer, and does not say what " +
			"GET /api/v1/projects/{name}/status answers for a deleted environment")
	})

	It("emits environment.deleted exactly once", func() {
		openQuestion("platform events reach a reader only as loop-console webhooks; the API offers no read of " +
			"platform_events, and loop-console's webhooks are not known to carry environment.deleted")
	})

	It("deletes the team", func() {
		Expect(engine.DeleteTenant(ctx, tenantID)).To(Succeed())
		openQuestion("what the deletion of a team leaves to observe on the delivery path: DELETE /api/v1/tenants/{id} " +
			"is answered before the deletion ends, and POST /api/v1/tenants/{id}/restore suggests a grace period")
	})
})
