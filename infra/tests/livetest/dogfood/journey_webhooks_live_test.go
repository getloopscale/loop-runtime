// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Webhooks: a user registers a webhook under the console's Settings, a deploy of their
// project sends it a deploy.succeeded delivery signed with the webhook's secret, an event
// loopdatabases posts for the team (database.size_warning) reaches it the same way, and once
// the webhook is deleted the next deploy sends nothing.
//
// The receiver is the probe app itself (fixtures/env-probe, POST /hook), deployed to the
// journey's own project and reached on its public URL, as a customer's receiver is. The
// console's delivery client refuses private addresses (loop-console internal/safehttp), and
// the public URL needs nothing beyond what staging already runs. A redeploy replaces the
// app's pods, so the receiver logs each delivery and the journey reads it from the runtime
// log stream, which keeps the lines of replaced pods.
//
// The chain under test (loop-console and loop-runtime):
//
//	loop-runtime   release activation stages deploy.succeeded in platform_events (the outbox),
//	               and POST /internal/v1/events records loopdatabases' event there
//	loop-console   deploy_event_enqueuer fans it out to the tenant's webhooks subscribed to
//	               the event, workspace_webhook_worker posts it with X-LoopScale-Event,
//	               Idempotency-Key and X-LoopScale-Signature: t=<unix>,v1=<HMAC-SHA256 of
//	               "<t>.<body>" with the webhook's secret>
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=webhooks
//
// LIVE pre-conditions: infra/validate/validate.sh points LOOP_RUNTIME_DOGFOOD_SESSION_PATH at
// the validation identity's Kratos session (an owner of its team, which the webhook routes
// require) and LOOP_RUNTIME_DOGFOOD_JWT_PATH at its engine token.
package dogfood

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// webhooksProject is the journey's own project; it is deleted at the end.
	webhooksProject = "webhooks-validate"
	// deliveryTimeout covers the enqueuer and the worker, which poll every five seconds
	// each, and one retry after a first attempt the receiver missed.
	deliveryTimeout = 3 * time.Minute
	// signatureTolerance is how far from now a receiver accepts a signature's timestamp.
	signatureTolerance = 5 * time.Minute
	// quietWindow is how long the journey watches for a delivery that must not come: more
	// than four polls of the enqueuer and of the worker.
	quietWindow = 30 * time.Second
)

type webhookDelivery struct {
	ID                 string  `json:"id"`
	EventType          string  `json:"event_type"`
	Status             string  `json:"status"`
	LastResponseStatus *int    `json:"last_response_status"`
	LastErrorMessage   *string `json:"last_error_message"`
}

var _ = Describe("Webhooks", Label("live", "dogfood", "webhooks"), Ordered, func() {
	var (
		ctx       context.Context
		cancel    context.CancelFunc
		env       Env
		engine    *Engine
		owner     *Browser
		target    ProbeTarget
		created   bool
		appURL    string
		buildID   string
		marker    string
		webhookID string
		secret    string
		deleted   bool
		delivered webhookDelivery
	)

	settings := func(method, path string, payload any) Response {
		GinkgoHelper()
		res, err := owner.Do(ctx, method, env.AppBaseURL+"/v1/settings/webhooks"+path, "application/json", payload, false)
		Expect(err).ToNot(HaveOccurred())
		return res
	}

	deliveries := func(ctx context.Context) ([]webhookDelivery, error) {
		res, err := owner.Do(ctx, http.MethodGet, env.AppBaseURL+"/v1/settings/webhooks/"+webhookID+"/deliveries", "application/json", nil, false)
		if err != nil {
			return nil, err
		}
		if res.Status != http.StatusOK {
			return nil, fmt.Errorf("GET deliveries answered %d: %s", res.Status, truncate(string(res.Body), 300))
		}
		var page struct {
			Deliveries []webhookDelivery `json:"deliveries"`
		}
		if err := json.Unmarshal(res.Body, &page); err != nil {
			return nil, err
		}
		return page.Deliveries, nil
	}

	// deploy submits a build and waits until its release is the active one.
	deploy := func(step string, request map[string]any) string {
		GinkgoHelper()
		id, err := engine.SubmitBuild(ctx, request)
		Expect(err).ToNot(HaveOccurred(), "%s: submit the build", step)
		Expect(WaitFor(ctx, step+": build "+id+" succeeds", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			build, err := engine.GetBuild(ctx, id)
			if err != nil {
				return false, err.Error()
			}
			if BuildOutcome(build.Status) == "failed" {
				Fail(fmt.Sprintf("%s: build %s ended %s: %s", step, id, build.Status, build.Error))
			}
			return BuildOutcome(build.Status) == "succeeded", "build status " + build.Status
		})).To(Succeed())
		Expect(WaitFor(ctx, step+": the release of build "+id+" becomes the active one", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, target.Name, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			if status.ActiveRelease == nil || status.ActiveRelease.BuildID != id {
				return false, "the active release is not of build " + id + ", sync " + status.SyncStatus
			}
			appURL = status.URL
			return appURL != "", "the active release has no URL"
		})).To(Succeed())
		return id
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), journeyBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred())
		engine = NewEngine(env, jwt)
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		owner, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())
		marker = "wh-" + randomToken(8)
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed run still removes
		// what it created.
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if webhookID != "" && !deleted {
			_, _ = owner.Do(cleanup, http.MethodDelete, env.AppBaseURL+"/v1/settings/webhooks/"+webhookID, "application/json", nil, false)
		}
		if created {
			if err := engine.json(cleanup, http.MethodDelete, "/api/v1/projects/"+url.PathEscape(target.Name), idempotencyKey(), nil, nil); err != nil {
				GinkgoWriter.Printf("cleanup: could not delete the project %s: %v\n", target.Name, err)
			}
		}
		cancel()
	})

	It("spec 1: the probe app, the webhook's receiver, is deployed to the journey's project", func() {
		var err error
		target, err = engine.EnsureProject(ctx, webhooksProject)
		Expect(err).ToNot(HaveOccurred(), "spec 1: create the project %s", webhooksProject)
		Expect(target.Reused).To(BeFalse(), "spec 1: the plan refused the project %s; the journey deploys only to its own", webhooksProject)
		created = true

		manifest, err := ProbeAppManifest(target.Name)
		Expect(err).ToNot(HaveOccurred())
		bundle, err := ProbeAppBundle(target.Name)
		Expect(err).ToNot(HaveOccurred())
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		Expect(err).ToNot(HaveOccurred(), "spec 1: upload the source")
		buildID = deploy("spec 1", map[string]any{
			"project_id": target.Name, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js"}},
		})
		Expect(WaitFor(ctx, "spec 1: GET "+appURL+"/health answers 200", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return false, err.Error()
			}
			return status == http.StatusOK, fmt.Sprintf("HTTP %d", status)
		})).To(Succeed())
	})

	It("spec 2: Settings registers a webhook for deploy events and shows its secret once", func() {
		Expect(appURL).ToNot(BeEmpty(), "spec 2 needs the app of spec 1")
		receiver := strings.TrimRight(appURL, "/") + "/hook?marker=" + marker
		res := settings(http.MethodPost, "", map[string]any{
			"url": receiver, "label": "staging-validate webhooks", "events": []string{"deploy.succeeded", "deploy.failed", "database.size_warning"},
		})
		Expect(res.Status).To(Equal(http.StatusOK), "POST /v1/settings/webhooks: %s", truncate(string(res.Body), 300))
		answer := res.JSON()
		webhookID, _ = answer["id"].(string)
		secret, _ = answer["secret"].(string)
		Expect(webhookID).To(MatchRegexp(`^wwh-[0-9a-f]{16}$`))
		Expect(secret).To(HavePrefix("whsec_"), "the registration answers no signing secret")

		res = settings(http.MethodGet, "/list", nil)
		Expect(res.Status).To(Equal(http.StatusOK))
		Expect(string(res.Body)).To(ContainSubstring(webhookID))
		Expect(string(res.Body)).ToNot(ContainSubstring(secret), "the list shows the signing secret again")
	})

	It("spec 3: a deploy sends the receiver a deploy.succeeded delivery with a valid signature", func() {
		Expect(webhookID).ToNot(BeEmpty(), "spec 3 needs the webhook of spec 2")
		deploy("spec 3", map[string]any{"redeploy_of": buildID})

		Expect(WaitFor(ctx, "spec 3: the console records a deploy.succeeded delivery the receiver answered 200", deliveryTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			list, err := deliveries(ctx)
			if err != nil {
				return false, err.Error()
			}
			state := "no deploy.succeeded delivery yet"
			for _, d := range list {
				if d.EventType != "deploy.succeeded" {
					continue
				}
				if d.Status == "delivered" && d.LastResponseStatus != nil && *d.LastResponseStatus == http.StatusOK {
					delivered = d
					return true, ""
				}
				state = "delivery " + d.ID + " is " + d.Status
				if d.LastErrorMessage != nil {
					state += ": " + *d.LastErrorMessage
				}
			}
			return false, state
		})).To(Succeed())

		var received ReceivedWebhook
		Expect(WaitFor(ctx, "spec 3: the receiver logged delivery "+delivered.ID, 2*time.Minute, pollInterval, func(ctx context.Context) (bool, string) {
			read, stop := context.WithTimeout(ctx, 20*time.Second)
			defer stop()
			lines, err := engine.LogLines(read, target.Name, ProbeEnvironment, "15m", func(line string) bool {
				r, ok := ParseReceivedWebhook(line)
				return ok && r.Marker == marker && r.IdempotencyKey == "delivery-"+delivered.ID
			})
			if err != nil {
				return false, err.Error()
			}
			if len(lines) == 0 {
				return false, "no webhook line with the marker and the delivery's idempotency key"
			}
			received, _ = ParseReceivedWebhook(lines[0])
			return true, ""
		})).To(Succeed())

		body, err := received.Body()
		Expect(err).ToNot(HaveOccurred())
		Expect(received.Event).To(Equal("deploy.succeeded"))
		Expect(VerifyWebhookSignature(secret, received.Signature, body, time.Now(), signatureTolerance)).To(Succeed(),
			"the delivery's %s does not verify with the webhook's secret", WebhookSignatureHeader)
		Expect(VerifyWebhookSignature("whsec_"+randomToken(32), received.Signature, body, time.Now(), signatureTolerance)).ToNot(Succeed(),
			"the signature verifies with any secret")
		var payload map[string]any
		Expect(json.Unmarshal(body, &payload)).To(Succeed(), "the delivery's body is not JSON: %s", truncate(string(body), 300))
		Expect(payload).To(HaveKeyWithValue("event", "deploy.succeeded"))
		Expect(payload).To(HaveKeyWithValue("project", target.Name))
		Expect(payload).To(HaveKeyWithValue("environment", ProbeEnvironment))
		Expect(payload).To(HaveKeyWithValue("status", "success"))
		Expect(payload["deploy_id"]).To(HavePrefix("d-"))
	})

	// A platform service's event goes through the same outbox and the same delivery
	// (getloopscale/loop-databases#18). The journey posts it as loopdatabases, with that
	// account's projected token, to the API's internal route.
	It("spec 3b: an event loopdatabases posts for the team reaches the receiver once, signed", func() {
		Expect(delivered.ID).ToNot(BeEmpty(), "spec 3b needs the webhook of spec 3")
		base := strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(base).ToNot(BeEmpty(), "set %s: validate.sh port-forwards the API's service", APIInternalURLEnv)
		out, err := HostKubectl(ctx, "--context", "core", "-n", planLimitsNamespace, "create", "token", "loopdatabases",
			"--audience", "loop-runtime-api", "--duration", "10m")
		Expect(err).ToNot(HaveOccurred(), "a token for loopdatabases")
		token := strings.TrimSpace(out)
		key := "staging-validate:" + marker
		event := map[string]any{
			"idempotency_key": key,
			"event_type":      "database.size_warning",
			"tenant_id":       target.TenantID,
			"payload": map[string]any{
				"event": "database.size_warning", "database": "staging-validate", "used_percent": 80, "marker": marker,
			},
		}
		post := func() (int, string) {
			GinkgoHelper()
			body, err := json.Marshal(event)
			Expect(err).ToNot(HaveOccurred())
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/internal/v1/events", bytes.NewReader(body))
			Expect(err).ToNot(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			res, err := http.DefaultClient.Do(req)
			Expect(err).ToNot(HaveOccurred(), "POST /internal/v1/events")
			defer res.Body.Close()
			answer, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			return res.StatusCode, string(answer)
		}
		status, answer := post()
		Expect(status).To(Equal(http.StatusCreated), "the first post of %s: %s", key, answer)
		status, answer = post()
		Expect(status).To(Equal(http.StatusOK), "the same event again: %s", answer)
		Expect(answer).To(ContainSubstring(`"created":false`))

		var (
			warning webhookDelivery
			copies  int
		)
		Expect(WaitFor(ctx, "spec 3b: the console records a database.size_warning delivery the receiver answered 200", deliveryTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			list, err := deliveries(ctx)
			if err != nil {
				return false, err.Error()
			}
			var found []webhookDelivery
			for _, d := range list {
				if d.EventType == "database.size_warning" {
					found = append(found, d)
				}
			}
			if len(found) == 0 {
				return false, "no database.size_warning delivery yet"
			}
			copies, warning = len(found), found[0]
			if warning.Status == "delivered" && warning.LastResponseStatus != nil && *warning.LastResponseStatus == http.StatusOK {
				return true, ""
			}
			return false, "delivery " + warning.ID + " is " + warning.Status
		})).To(Succeed())
		Expect(copies).To(Equal(1), "the event posted twice with one key was delivered %d times", copies)

		var received ReceivedWebhook
		Expect(WaitFor(ctx, "spec 3b: the receiver logged delivery "+warning.ID, 2*time.Minute, pollInterval, func(ctx context.Context) (bool, string) {
			read, stop := context.WithTimeout(ctx, 20*time.Second)
			defer stop()
			lines, err := engine.LogLines(read, target.Name, ProbeEnvironment, "15m", func(line string) bool {
				r, ok := ParseReceivedWebhook(line)
				return ok && r.Marker == marker && r.IdempotencyKey == "delivery-"+warning.ID
			})
			if err != nil {
				return false, err.Error()
			}
			if len(lines) == 0 {
				return false, "no webhook line with the marker and the delivery's idempotency key"
			}
			received, _ = ParseReceivedWebhook(lines[0])
			return true, ""
		})).To(Succeed())
		body, err := received.Body()
		Expect(err).ToNot(HaveOccurred())
		Expect(received.Event).To(Equal("database.size_warning"))
		Expect(VerifyWebhookSignature(secret, received.Signature, body, time.Now(), signatureTolerance)).To(Succeed(),
			"the delivery's %s does not verify with the webhook's secret", WebhookSignatureHeader)
		var payload map[string]any
		Expect(json.Unmarshal(body, &payload)).To(Succeed(), "the delivery's body is not JSON: %s", truncate(string(body), 300))
		Expect(payload).To(HaveKeyWithValue("event", "database.size_warning"))
		Expect(payload).To(HaveKeyWithValue("marker", marker))
	})

	It("spec 4: deleting the webhook removes it, and the next deploy sends nothing", func() {
		Expect(delivered.ID).ToNot(BeEmpty(), "spec 4 needs the delivery of spec 3")
		res := settings(http.MethodDelete, "/"+webhookID, nil)
		Expect(res.Status).To(Equal(http.StatusNoContent), "DELETE /v1/settings/webhooks/%s: %s", webhookID, truncate(string(res.Body), 300))
		deleted = true
		res = settings(http.MethodGet, "/list", nil)
		Expect(res.Status).To(Equal(http.StatusOK))
		Expect(string(res.Body)).ToNot(ContainSubstring(webhookID), "the deleted webhook is still listed")
		res = settings(http.MethodDelete, "/"+webhookID, nil)
		Expect(res.Status).To(Equal(http.StatusNotFound), "a second delete answered %d", res.Status)

		before, err := deliveries(ctx)
		Expect(err).ToNot(HaveOccurred())
		deploy("spec 4", map[string]any{"redeploy_of": buildID})
		Consistently(func() (int, error) {
			after, err := deliveries(ctx)
			return len(after), err
		}).WithContext(ctx).WithTimeout(quietWindow).WithPolling(pollInterval).Should(Equal(len(before)),
			"the deleted webhook got a delivery for the deploy after its deletion")
	})
})
