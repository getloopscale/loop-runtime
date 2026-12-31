// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Environment deletion: an environment the cell operator delivers on cell-1 is emptied and
// deleted, its tenant is deleted, and the cell keeps nothing of either.
//
// The journey signs up a new account and, before the account has any project, pins its team to
// cell-1 through the admin route (the every-cell pin), so production is born there. The team is
// the journey's own: no tenant that already has an environment is ever moved. It then:
//
//  1. deploys the probe app to production and registers a webhook on the console
//     (POST /v1/settings/webhooks) whose receiver is that app's POST /hook, for
//     environment.deleted. The receiver lives outside the environment the journey deletes;
//  2. creates a second environment and deploys the probe app to it, through the cell operator
//     (an EnvironmentRelease is in its namespace);
//  3. removes that environment's only app, twice: both answers name one remove_app operation,
//     and the environment becomes empty, with no apps;
//  4. deletes the environment and follows the deletion until the API reports it done. Its status
//     then answers 404 ENVIRONMENT_DELETED; the outbox, read as the platform's background role
//     in a read-only transaction, keeps the environment marked deleted with no active revision
//     and one environment.deleted event; none of its namespaces is left on cell-1, and no
//     object of any listable type carries its labels on any cell of the run;
//  5. finds exactly one environment.deleted event at the receiver. loop-console sends a receiver
//     neither the event's platform_events id nor its idempotency key (its Idempotency-Key header
//     names the delivery), so the event is told by the environment_uid and operation_id of its
//     body: two deliveries of one event count once, two events fail;
//  6. deletes the team, waits through its grace period on the customer path, never an admin
//     shortcut, until the deletion reports it deleted, and finds no namespace of the team on
//     cell-1.
//
// The labels of step 4 come from the environment's namespace on cell-1, read before the deletion,
// so the journey never guesses what the cell writes. The selector has the environment label and
// the tenant label: on the GitOps path the environment label holds the environment's name, which
// other tenants of the cell share.
//
// The journey stays out of JOURNEYS until the API removes apps, answers ENVIRONMENT_DELETED,
// emits environment.deleted and ends a team's deletion after its grace period.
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
	// environmentDeletionTarget is the environment the journey empties and deletes; production
	// keeps the webhook's receiver.
	environmentDeletionTarget = "deletion-target"
	// environmentDeletionCell is the cell whose environments the cell operator delivers.
	environmentDeletionCell = "cell-1"
	// environmentDeletionBudget bounds the whole journey: two first deploys, the removal, the
	// deletion, the event and the team's grace period.
	environmentDeletionBudget = 45 * time.Minute
	// appRemovalTimeout bounds the wait for the environment to be empty once its app is removed.
	appRemovalTimeout = 5 * time.Minute
	// environmentDeletionTimeout bounds the wait for the API to report the deletion done, which
	// it does only after the cell confirmed the namespaces absent (plan section 6.4).
	environmentDeletionTimeout = 10 * time.Minute
	// environmentEventDeadline bounds the wait for environment.deleted at the receiver: the
	// console's enqueuer and worker poll every five seconds each, and a first attempt the
	// receiver missed is retried.
	environmentEventDeadline = 3 * time.Minute
	// environmentEventQuiet is how long the journey keeps reading the receiver after the first
	// event for a second one: more than four polls of the enqueuer and of the worker.
	environmentEventQuiet = 30 * time.Second
	// tenantDeletionTimeout bounds the team's deletion: staging's grace period of five minutes,
	// then the deletion itself.
	tenantDeletionTimeout = 12 * time.Minute
	// cleanupTimeout bounds the clean-up after the journey, on a context of its own.
	cleanupTimeout = 3 * time.Minute
)

var _ = Describe("Environment deletion on the cell operator", Label("live", "dogfood", "environment-deletion"), Ordered, func() {
	var (
		ctx           context.Context
		cancel        context.CancelFunc
		env           Env
		core          string
		apiBase       string
		operator      string
		identityID    string
		owner         *Browser
		engine        *Engine
		tenantID      string
		tenantDeleted bool
		marker        string
		webhookID     string
		secret        string
		namespace     string
		selector      string
		namespaces    []string
		reader        *DeliveryReader
	)

	// deployProbe deploys the probe app to an environment of the project and returns its URL
	// once its release is ACTIVE and it answers /health.
	deployProbe := func(environment string) string {
		GinkgoHelper()
		manifest, err := ProbeAppManifest(environmentDeletionProject)
		Expect(err).ToNot(HaveOccurred())
		bundle, err := ProbeAppBundle(environmentDeletionProject)
		Expect(err).ToNot(HaveOccurred())
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		Expect(err).ToNot(HaveOccurred())
		buildID, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": environmentDeletionProject, "environment": environment, "commit_sha": sourceID,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
			}},
		})
		Expect(err).ToNot(HaveOccurred())
		var appURL string
		Expect(WaitFor(ctx, environment+": the release of build "+buildID+" is ACTIVE and serves /health", buildTimeout+releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, environmentDeletionProject, environment)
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
			appURL = status.URL
			return code == http.StatusOK, fmt.Sprintf("GET %s/health: HTTP %d", status.URL, code)
		})).To(Succeed())
		return appURL
	}

	// receivedEvents reads the receiver's log and returns the distinct events of eventType it
	// logged with the journey's marker.
	receivedEvents := func(ctx context.Context, eventType string) ([]EnvironmentEvent, []ReceivedWebhook, error) {
		read, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		lines, err := engine.LogLines(read, environmentDeletionProject, ProbeEnvironment, "60m", func(line string) bool {
			r, ok := ParseReceivedWebhook(line)
			return ok && r.Marker == marker
		})
		if err != nil {
			return nil, nil, err
		}
		received := make([]ReceivedWebhook, 0, len(lines))
		for _, line := range lines {
			r, _ := ParseReceivedWebhook(line)
			received = append(received, r)
		}
		events, err := DistinctEnvironmentEvents(received, marker, eventType)
		return events, received, err
	}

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
		reader, err = OpenDeliveryReader(ctx, HostKubectl, core)
		Expect(err).ToNot(HaveOccurred(), "open the outbox read")
		marker = "env-deletion-" + randomToken(8)
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed journey still
		// removes what it created. A step that already deleted something finds it gone.
		cleanup, stop := context.WithTimeout(context.Background(), cleanupTimeout)
		defer stop()
		var failures []error
		if !tenantDeleted {
			if webhookID != "" {
				if res, err := owner.Do(cleanup, http.MethodDelete, env.AppBaseURL+"/v1/settings/webhooks/"+webhookID, "application/json", nil, false); err != nil {
					failures = append(failures, fmt.Errorf("delete the webhook %s: %w", webhookID, err))
				} else if res.Status != http.StatusNoContent && res.Status != http.StatusNotFound {
					failures = append(failures, fmt.Errorf("delete the webhook %s: HTTP %d", webhookID, res.Status))
				}
			}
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
		}
		if reader != nil {
			if err := reader.Close(cleanup); err != nil {
				failures = append(failures, fmt.Errorf("close the outbox read: %w", err))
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

	It("pins a new team to cell-1 before it has a project", func() {
		email := SinkAddress("env-deletion", time.Now())
		password, err := NewPassword()
		Expect(err).ToNot(HaveOccurred())
		var answer Response
		owner, answer, err = SignUp(ctx, env, email, password)
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.Status).To(Equal(http.StatusOK), "sign up: %s", truncate(string(answer.Body), 300))
		identityID, err = owner.IdentityID(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		exchanged, err := owner.ExchangeSession(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		token, _ := exchanged.JSON()["access_token"].(string)
		Expect(exchanged.Status == http.StatusOK && token != "").To(BeTrue(), "the session was not exchanged for a token (HTTP %d)", exchanged.Status)
		engine = NewEngine(env, token)
		tenantID, err = JWTTenant(token)
		Expect(err).ToNot(HaveOccurred())

		pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, environmentDeletionCell)
		Expect(err).ToNot(HaveOccurred())
		Expect(pinned.NewCell).To(Equal(environmentDeletionCell))
		placed, err := TenantCell(ctx, HostKubectl, core, tenantID)
		Expect(err).ToNot(HaveOccurred())
		Expect(placed).To(Equal(environmentDeletionCell), "the Tenant %s after the pin", tenantID)

		team, err := engine.CreateProject(ctx, environmentDeletionProject)
		Expect(err).ToNot(HaveOccurred())
		Expect(team).To(Equal(tenantID), "the project was created on another team than the pinned one")
	})

	It("registers a webhook whose receiver is the probe app on production", func() {
		appURL := deployProbe(ProbeEnvironment)
		res, err := owner.Do(ctx, http.MethodPost, env.AppBaseURL+"/v1/settings/webhooks", "application/json", map[string]any{
			"url": strings.TrimRight(appURL, "/") + "/hook?marker=" + marker, "label": "staging-validate environment deletion",
			"events": []string{"environment.deleted"},
		}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(http.StatusOK), "POST /v1/settings/webhooks: %s", truncate(string(res.Body), 300))
		webhookID, _ = res.JSON()["id"].(string)
		secret, _ = res.JSON()["secret"].(string)
		Expect(webhookID).To(MatchRegexp(`^wwh-[0-9a-f]{16}$`))
		Expect(secret).ToNot(BeEmpty(), "the webhook was registered without its signing secret")
	})

	It("deploys the probe app on a second environment through the cell operator", func() {
		Expect(engine.json(ctx, http.MethodPost, "/api/v1/environments", idempotencyKey(),
			map[string]string{"name": environmentDeletionTarget, "project": environmentDeletionProject}, nil)).To(Succeed())
		deployProbe(environmentDeletionTarget)

		// The cell operator delivered it: an EnvironmentRelease is in the namespace. On the
		// GitOps path there is none, and the deletion below would prove nothing about the
		// operator's.
		namespace = TenantNamespace(tenantID, environmentDeletionProject, environmentDeletionTarget)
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

	It("leaves the environment empty once its only app is removed", func() {
		removed, err := engine.RemoveApp(ctx, environmentDeletionProject, environmentDeletionTarget, ProbeApp)
		Expect(err).ToNot(HaveOccurred())
		again, err := engine.RemoveApp(ctx, environmentDeletionProject, environmentDeletionTarget, ProbeApp)
		Expect(err).ToNot(HaveOccurred())
		Expect(again.OperationID).To(Equal(removed.OperationID), "a repeated removal started another operation")

		Expect(WaitFor(ctx, "the environment "+environmentDeletionTarget+" is empty", appRemovalTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			detail, err := engine.Environment(ctx, environmentDeletionProject, environmentDeletionTarget)
			if err != nil {
				return false, err.Error()
			}
			return detail.State == "empty" && len(detail.Apps) == 0, fmt.Sprintf("state %q with %d apps", detail.State, len(detail.Apps))
		})).To(Succeed())
	})

	It("deletes the environment and the cell keeps nothing of it", func() {
		deletion, stop := context.WithTimeout(ctx, environmentDeletionTimeout)
		defer stop()
		environmentUID, err := reader.LiveEnvironmentUID(ctx, tenantID, environmentDeletionProject, environmentDeletionTarget)
		Expect(err).ToNot(HaveOccurred())
		Expect(engine.DeleteEnvironment(deletion, environmentDeletionProject, environmentDeletionTarget)).To(Succeed())
		Expect(engine.DeletedEnvironment(ctx, environmentDeletionProject, environmentDeletionTarget)).To(Succeed())

		// The public route answers 404 above; the outbox is where the pointer it served the
		// environment by was cleared, and where the deletion's one event was written.
		state, err := reader.State(ctx, environmentUID)
		Expect(err).ToNot(HaveOccurred())
		Expect(OutboxDeletionProblems(state)).To(BeEmpty(), "the outbox after the deletion of %s", environmentUID)

		// The API reports the deletion done only after the cell confirmed the absence, so the
		// cell is read once, with no wait: anything left now is left for good.
		left, err := NamespacesLeft(ctx, HostKubectl, environmentDeletionCell, namespaces)
		Expect(err).ToNot(HaveOccurred())
		Expect(left).To(BeEmpty(), "namespaces of the deleted environment still on %s", environmentDeletionCell)
		// Every cell, not only the one that delivered it: a copy left elsewhere is not deleted.
		objects, err := LabelledObjectsOnCells(ctx, HostKubectl, CellContexts(), selector)
		Expect(err).ToNot(HaveOccurred())
		Expect(objects).To(BeEmpty(), "objects with %s still on the cells", selector)
	})

	It("emits environment.deleted exactly once", func() {
		var events []EnvironmentEvent
		var received []ReceivedWebhook
		Expect(WaitFor(ctx, "the receiver logs environment.deleted", environmentEventDeadline, pollInterval, func(ctx context.Context) (bool, string) {
			var err error
			events, received, err = receivedEvents(ctx, "environment.deleted")
			if err != nil {
				return false, err.Error()
			}
			return len(events) > 0, fmt.Sprintf("%d deliveries with the marker, %d environment.deleted events", len(received), len(events))
		})).To(Succeed())

		// A second event would come within the console's polls: read again after them.
		select {
		case <-ctx.Done():
			Fail("the journey's budget ended before the quiet window: " + ctx.Err().Error())
		case <-time.After(environmentEventQuiet):
		}
		events, received, err := receivedEvents(ctx, "environment.deleted")
		Expect(err).ToNot(HaveOccurred())
		Expect(events).To(HaveLen(1), "environment.deleted events at the receiver: %+v", events)
		Expect(events[0].Project).To(Equal(environmentDeletionProject))
		Expect(events[0].Environment).To(Equal(environmentDeletionTarget))
		for _, r := range received {
			body, err := r.Body()
			Expect(err).ToNot(HaveOccurred())
			Expect(VerifyWebhookSignature(secret, r.Signature, body, time.Now(), signatureTolerance)).To(Succeed(),
				"delivery %s does not verify with the webhook's secret", r.IdempotencyKey)
		}
	})

	It("deletes the team after its grace period", func() {
		request, err := engine.RequestTenantDeletion(ctx, tenantID)
		Expect(err).ToNot(HaveOccurred())
		By("the team's grace period ends at " + request.GraceUntil)
		Expect(WaitFor(ctx, "the deletion of team "+tenantID+" ends", tenantDeletionTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.TenantDeletionStatus(ctx, tenantID)
			if err != nil {
				return false, err.Error()
			}
			return status == "deleted", "status " + status
		})).To(Succeed())
		tenantDeleted = true

		left, err := EnvironmentNamespaces(ctx, HostKubectl, environmentDeletionCell, TenantLabelKey+"="+tenantID)
		Expect(err).ToNot(HaveOccurred())
		Expect(left).To(BeEmpty(), "namespaces of team %s on %s after its deletion", tenantID, environmentDeletionCell)
	})
})
