// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Scale, pause and resume on a cell that delivers through its operator: the journey of the third
// slice of the operator delivery. A new account's team is pinned to cell-1 through the admin route
// (POST /api/v1/admin/tenants/pin, with the operator secret of the Secret loop-runtime-api-admin
// on core) before it has a project, so its environment is born there. The team moves to Pro the
// way a customer's does (UpgradeTeamToPro): starter allows 2 replicas. Then:
//
//  1. it deploys v1 of the probe app, the journey's one build;
//  2. it scales to 2 and 3. After each step the API reports that count, the active release is
//     still v1's, and the cell runs exactly that many ready pods of the same Deployment;
//  3. at 3 replicas it deploys v2 and rolls back. v2 is a redeploy of v1's source: the API
//     reuses v1's image by digest (RedeployedTheSameImage), so v2 is a release of its own with
//     nothing to build. v2 takes the saved scale of 3; the rollback reactivates v1, the release
//     v2 superseded, and the environment keeps the scale of 3, in the API and in Ready pods;
//  4. it scales back to 2;
//  5. it pauses (POST /pause, under an Idempotency-Key). The API lists the environment paused
//     with every component Paused, the canonical ScaledObject carries
//     autoscaling.keda.sh/paused-replicas "0", and no pod exists. For the whole of
//     pauseHoldWindow every request to the public URL gets 503 with Retry-After and
//     X-Loopscale-State: paused, and no pod comes up. The same pause sent again under the same
//     key answers the same operation and changes nothing, and a pause under a new key answers
//     409 ENVIRONMENT_ALREADY_PAUSED;
//  6. it resumes. The annotation is gone from the same ScaledObject, the app serves at 2 again,
//     and a second resume answers 409 ENVIRONMENT_NOT_PAUSED.
//
// From step 2 to step 4 a RouteWatch asks the public URL for its version four times a second,
// until the cell runs the step's scale on one Deployment, and every request must be answered 200
// with v1's marker: an error or any other status fails the journey (JudgeRouteSwitch). v1 and
// v2 run the same image and answer the same marker, so the watch proves no request failed
// across the deploy and the rollback, and the API and the cell prove which release serves.
// Which version answers after a switch is the cell operator rollback journey's to prove.
//
// Every wait has a named deadline, and the journey never deletes or edits a cell object itself.
// At the end, whatever happened, it deletes the project, asks for the team's deletion, deletes
// the Stripe customer and the account's identity. Deleting an environment that the operator
// delivers is the second slice's work; until it lands, the cleanup is the one of today.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=scale-pause-resume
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
	// scalePauseProject is the account's one project.
	scalePauseProject = "scale-pause"
	// scalePauseBudget bounds the whole journey: one build, two releases and a rollback, four
	// scale steps, the pause and its hold and the resume. It is a ceiling, not a measure: the
	// build and the pauseHoldWindow are the long waits, and every other step settles in seconds.
	scalePauseBudget = 12 * time.Minute
	// proUpgradeTimeout bounds the wait for the engine to enforce Pro after the payment.
	proUpgradeTimeout = 2 * time.Minute
	// scaleStepTimeout bounds one change of the replica count, the new pods ready included.
	scaleStepTimeout = 4 * time.Minute
	// pauseSettleTimeout bounds a pause from the API's answer to no pod left on the cell.
	pauseSettleTimeout = 3 * time.Minute
	// pauseHoldWindow is how long the journey watches a paused app, requesting its URL every
	// pausePokeInterval. KEDA reads each ScaledObject every 30 s (PollingInterval in
	// api/internal/manifests/renderer_deployment.go), so a pause that does not hold the workload
	// at zero shows as a pod within two polls.
	pauseHoldWindow   = 60 * time.Second
	pausePokeInterval = 5 * time.Second
	// stepPoll is how often a scale, pause or resume step reads the API and the cell:
	// each of those settles in seconds, and a 5 s poll would add up to 5 s to every step.
	stepPoll = 2 * time.Second
	// rollbackKeptScale is the scale the deploy and the rollback of step 3 must keep.
	rollbackKeptScale = 3
	// persistedScale is the scale saved before the pause, which the resume restores.
	persistedScale = 2
)

var _ = Describe("Scale, pause and resume on an operator cell", Label("live", "dogfood", "scale-pause-resume"), Ordered, func() {
	var (
		ctx       context.Context
		cancel    context.CancelFunc
		env       Env
		engine    *Engine
		cleanup   []func(context.Context) error
		tenantID  string
		appURL    string
		run       string
		v1        string
		v1Build   Build
		v1Release string
		releaseID string // the release that must stay active through a change of scale
		workload  Workload
		chainUID  string
		pauseKey  string
		paused    PauseAnswer
		kubectl   = Kubectl(HostKubectl)
	)

	must := func(step string, err error) {
		GinkgoHelper()
		if err != nil {
			Fail(step + ": " + err.Error())
		}
	}

	// apiState checks the scale config the API reports, and the release that must stay active.
	apiState := func(ctx context.Context, want func(ScalingState) bool) (bool, string) {
		state, err := engine.Scaling(ctx, scalePauseProject, ProbeEnvironment)
		if err != nil {
			return false, err.Error()
		}
		if state.ActiveReleaseID != releaseID {
			return false, fmt.Sprintf("the active release is %q, want %s: a change of scale reuses the release", state.ActiveReleaseID, releaseID)
		}
		return want(state), state.String()
	}

	// sameDeployment reads the workload and fails when the Deployment is not the one recorded.
	sameDeployment := func(ctx context.Context) (WorkloadScale, error) {
		scale, err := ReadWorkloadScale(ctx, kubectl, workload)
		if err != nil {
			return scale, err
		}
		if scale.UID != workload.UID {
			return scale, fmt.Errorf("the Deployment %s has UID %s, want %s: a change of scale reuses the workload", workload, scale.UID, workload.UID)
		}
		return scale, nil
	}

	// deploy submits a build of version, waits until its release is ACTIVE and returns the
	// release id, when the API was seen reporting it, and the build. The probe app's bundle is
	// the same bytes for the same version, so a second deploy of a version reuses its image.
	deploy := func(step, version string) (string, time.Time, Build) {
		GinkgoHelper()
		manifest, err := ProbeAppManifest(scalePauseProject)
		must(step+": the manifest", err)
		bundle, err := VersionedProbeAppBundle(scalePauseProject, version)
		must(step+": the bundle", err)
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		must(step+": upload the source", err)
		buildID, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": scalePauseProject, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
			}},
		})
		must(step+": submit the build", err)
		var build Build
		must(step, WaitFor(ctx, "build "+buildID+" succeeds", buildTimeout, stepPoll, func(ctx context.Context) (bool, string) {
			var err error
			build, err = engine.GetBuild(ctx, buildID)
			if err != nil {
				return false, err.Error()
			}
			if BuildOutcome(build.Status) == "failed" {
				Fail(fmt.Sprintf("%s: build %s ended %s: %s", step, buildID, build.Status, build.Error))
			}
			return BuildOutcome(build.Status) == "succeeded", "build status " + build.Status
		}))
		id, at := activeRelease(ctx, engine, step+": the release of build "+buildID+" is ACTIVE", func(_, id string) bool { return id == buildID }, &appURL)
		return id, at, build
	}

	// watchFrom starts a watch of the public URL.
	watchFrom := func() *RouteWatch {
		return WatchRoute(ctx, env.HTTPClient, appURL, routeWatchInterval, routeRequestTimeout)
	}

	// judge stops a watch and fails the step on any request not answered 200 with v1's marker.
	// Each step calls it once the cell runs the step's scale on one Deployment, so the watch
	// covers the whole change, the old pods going away included, with no fixed window.
	judge := func(step string, watch *RouteWatch, since time.Time) {
		GinkgoHelper()
		samples := watch.Stop()
		must(step, JudgeRouteSwitch(samples, v1, v1, since))
		By(fmt.Sprintf("%s: %s answered %d requests, none failed", step, appURL, len(samples)))
	}

	// scaleTo saves a fixed scale and waits until the API and the cell both run it.
	scaleTo := func(step string, replicas int) {
		GinkgoHelper()
		status, err := engine.ScaleAnswer(ctx, scalePauseProject, ProbeEnvironment, ProbeApp, replicas)
		must(step+fmt.Sprintf(": scale to %d", replicas), err)
		By(fmt.Sprintf("%s: scale to %d answered %q", step, replicas, status))
		must(step, WaitFor(ctx, fmt.Sprintf("the app serves at %d replicas", replicas), scaleStepTimeout, stepPoll, func(ctx context.Context) (bool, string) {
			ok, state := apiState(ctx, func(s ScalingState) bool { return s.Replicas == replicas })
			if !ok {
				return false, "API: " + state
			}
			scale, err := sameDeployment(ctx)
			if err != nil {
				return false, err.Error()
			}
			return ServingAt(scale, replicas)
		}))
	}

	// keepsScale waits until the environment runs replicas Ready pods of one Deployment, the API
	// reports that scale, and records that Deployment.
	keepsScale := func(step string, replicas int) {
		GinkgoHelper()
		must(step, WaitFor(ctx, fmt.Sprintf("the environment keeps the scale of %d", replicas), scaleStepTimeout, stepPoll, func(ctx context.Context) (bool, string) {
			ok, state := apiState(ctx, func(s ScalingState) bool { return s.Replicas == replicas })
			if !ok {
				return false, "API: " + state
			}
			found, err := TenantDeployment(ctx, kubectl, operatorDeliveryCell, tenantID, ProbeApp)
			if err != nil {
				return false, err.Error()
			}
			ready, err := ReadyAppPods(ctx, kubectl, operatorDeliveryCell, found.Namespace, ProbeApp)
			if err != nil {
				return false, err.Error()
			}
			if ready != replicas {
				return false, fmt.Sprintf("API: %s; %d Ready pods", state, ready)
			}
			workload = found
			return true, ""
		}))
	}

	// Every step logs how long it took, so the budget can follow what each step waits for. A
	// failed step keeps what the cell said about the revision, which the cleanup deletes with
	// the namespace.
	AfterEach(func() {
		report := CurrentSpecReport()
		AddReportEntry("step time", fmt.Sprintf("scale-pause-resume: %s took %.0f s", report.LeafNodeText, time.Since(report.StartTime).Seconds()), ReportEntryVisibilityAlways)
		if report.Failed() && workload.Namespace != "" {
			read, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			AddReportEntry("cell state", cellState(read, kubectl, workload), ReportEntryVisibilityFailureOrVerbose)
		}
	})

	BeforeAll(func() {
		setupStarted := time.Now()
		defer func() {
			AddReportEntry("step time", fmt.Sprintf("scale-pause-resume: the set up took %.0f s", time.Since(setupStarted).Seconds()), ReportEntryVisibilityAlways)
		}()
		ctx, cancel = context.WithTimeout(context.Background(), scalePauseBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
		core := os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the admin secret and the Tenant are read on core", CoreContextEnv)
		apiBase := strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)
		operator, err := AdminServiceSecret(ctx, kubectl, core)
		Expect(err).ToNot(HaveOccurred())
		account, err := loadStripeAccount()
		Expect(err).ToNot(HaveOccurred())
		stripe := NewStripeTestMode(account)
		run = fmt.Sprintf("%d", time.Now().UnixNano())
		v1 = "scale-v1-" + run

		email := SinkAddress("scale-pause", time.Now())
		password, err := NewPassword()
		Expect(err).ToNot(HaveOccurred())
		browser, answer, err := SignUp(ctx, env, email, password)
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.Status).To(Equal(http.StatusOK), "sign up: %s", truncate(string(answer.Body), 300))
		identityID, err := browser.IdentityID(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		cleanup = append(cleanup, func(ctx context.Context) error {
			return DeleteIdentity(ctx, env.HTTPClient, KratosAdminURL(), identityID)
		})
		exchanged, err := browser.ExchangeSession(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		token, _ := exchanged.JSON()["access_token"].(string)
		Expect(exchanged.Status).To(Equal(http.StatusOK))
		Expect(token).ToNot(BeEmpty(), "the session of the new account was not exchanged for a token")
		engine = NewEngine(env, token)

		// The pin comes before the project, so the environment is born on cell-1: a team with a
		// live environment cannot be moved.
		tenantID = claimTenant(tokenClaims(token))
		Expect(tenantID).ToNot(BeEmpty(), "the access token names no team")
		cleanup = append(cleanup, func(ctx context.Context) error { return engine.DeleteTenant(ctx, tenantID) })
		pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, operatorDeliveryCell)
		Expect(err).ToNot(HaveOccurred())
		Expect(pinned.NewCell).To(Equal(operatorDeliveryCell))

		upgrade, err := UpgradeTeamToPro(ctx, env, token, stripe, proUpgradeTimeout, stepPoll)
		if upgrade.CustomerID != "" {
			cleanup = append(cleanup, func(ctx context.Context) error { return stripe.DeleteCustomer(ctx, upgrade.CustomerID) })
		}
		Expect(err).ToNot(HaveOccurred(), "the steps need 3 replicas and min 0, which the starter plan refuses")

		team, err := engine.CreateProject(ctx, scalePauseProject)
		Expect(err).ToNot(HaveOccurred())
		Expect(team).To(Equal(tenantID), "the project was created in another team than the one pinned")
		cleanup = append(cleanup, func(ctx context.Context) error { return engine.DeleteProject(ctx, scalePauseProject) })
		placed, err := TenantCell(ctx, kubectl, core, tenantID)
		Expect(err).ToNot(HaveOccurred())
		Expect(placed).To(Equal(operatorDeliveryCell), "the Tenant %s after the pin", tenantID)
	})

	AfterAll(func() {
		if cancel != nil {
			cancel()
		}
		// A context of its own: the journey's may be spent, and a failed journey still removes
		// what it created. The project goes first, the identity last.
		removal, stop := context.WithTimeout(context.Background(), 3*time.Minute)
		defer stop()
		var failures []error
		for i := len(cleanup) - 1; i >= 0; i-- {
			if err := cleanup[i](removal); err != nil {
				failures = append(failures, err)
			}
		}
		Expect(errors.Join(failures...)).To(Succeed(), "remove what the journey created")
	})

	It("step 1: deploys v1 of the probe app on cell-1", func() {
		v1Release, _, v1Build = deploy("step 1", v1)
		releaseID = v1Release
		var err error
		workload, err = TenantDeployment(ctx, kubectl, operatorDeliveryCell, tenantID, ProbeApp)
		must("step 1", err)
		By("step 1: the app runs as " + workload.String())
	})

	It("step 2: scales to 2 and 3 replicas on the same release and the same Deployment, with no failed request", func() {
		watch := watchFrom()
		started := time.Now()
		scaleTo("step 2", 2)
		scaleTo("step 2", rollbackKeptScale)
		judge("step 2", watch, started)
	})

	It("step 3: a deploy and a rollback keep the changed scale, with no failed request", func() {
		watch := watchFrom()
		v2Release, switchedAt, v2Build := deploy("step 3: deploy v2", v1)
		Expect(v2Release).ToNot(Equal(v1Release), "step 3: v2 has a release of its own")
		must("step 3: deploy v2", RedeployedTheSameImage(v1Build, v2Build, ProbeApp))
		releaseID = v2Release
		keepsScale("step 3: v2", rollbackKeptScale)
		judge("step 3: deploy v2", watch, switchedAt)

		watch = watchFrom()
		reactivated, err := engine.Rollback(ctx, scalePauseProject, ProbeEnvironment)
		must("step 3: roll back", err)
		Expect(reactivated).To(Equal(v1Release),
			"step 3: the rollback target is the last release that was ACTIVE, v1's, which v2 superseded")
		_, switchedAt = activeRelease(ctx, engine, "step 3: release "+v1Release+" is ACTIVE again", func(id, _ string) bool { return id == v1Release }, &appURL)
		releaseID = v1Release
		keepsScale("step 3: the rollback", rollbackKeptScale)
		judge("step 3: roll back", watch, switchedAt)
	})

	It("step 4: scales back to 2 with no failed request", func() {
		watch := watchFrom()
		started := time.Now()
		scaleTo("step 4", persistedScale)
		judge("step 4", watch, started)
	})

	It("step 5: pauses with no pod left and a URL that answers paused without waking the app", func() {
		pauseKey = "scale-pause-" + run
		var err error
		paused, err = engine.PauseEnvironment(ctx, scalePauseProject, ProbeEnvironment, pauseKey)
		must("step 5: pause", err)
		Expect(paused.Status).To(Equal("pending"), "step 5: the pause answered %+v", paused)

		must("step 5", WaitFor(ctx, "the pause holds the app at zero", pauseSettleTimeout, stepPoll, func(ctx context.Context) (bool, string) {
			// The scale persisted before the pause stays the API's config: the resume restores it.
			ok, state := apiState(ctx, func(s ScalingState) bool { return s.Replicas == persistedScale })
			if !ok {
				return false, "API: " + state
			}
			listed, err := engine.EnvironmentPauseState(ctx, scalePauseProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			if ok, why := AllPaused(listed); !ok {
				return false, why
			}
			scale, err := sameDeployment(ctx)
			if err != nil {
				return false, err.Error()
			}
			chain, found, err := CanonicalScaledObject(ctx, kubectl, workload)
			if err != nil {
				return false, err.Error()
			}
			chainUID = chain.UID
			return PausedAtZero(scale, chain, found)
		}))

		answers, err := HoldAtZero(ctx, "step 5: the paused app stays at zero", pauseHoldWindow, pausePokeInterval, sameDeployment,
			func(ctx context.Context) PausedRouteAnswer {
				return AskPausedRoute(ctx, env.HTTPClient, appURL+"/version?marker="+run+"-paused", routeRequestTimeout)
			})
		must("step 5", err)
		By(fmt.Sprintf("step 5: the paused URL answered %d requests as paused", len(answers)))

		again, err := engine.PauseEnvironment(ctx, scalePauseProject, ProbeEnvironment, pauseKey)
		must("step 5: pause again under the same key", err)
		Expect(again.OperationID).To(Equal(paused.OperationID), "step 5: the same key asked for another pause")
		scale, err := sameDeployment(ctx)
		must("step 5: read the workload after the repeated pause", err)
		chain, found, err := CanonicalScaledObject(ctx, kubectl, workload)
		must("step 5: read the ScaledObject after the repeated pause", err)
		ok, state := PausedAtZero(scale, chain, found)
		Expect(ok).To(BeTrue(), "step 5: the repeated pause changed the paused app: %s", state)
		Expect(chain.UID).To(Equal(chainUID), "step 5: the repeated pause replaced the ScaledObject")

		_, err = engine.PauseEnvironment(ctx, scalePauseProject, ProbeEnvironment, pauseKey+"-again")
		Expect(IsConflict(err, "ENVIRONMENT_ALREADY_PAUSED")).To(BeTrue(),
			"step 5: a pause of a paused environment under a new key: got %v, want 409 ENVIRONMENT_ALREADY_PAUSED", err)
	})

	It("step 6: resumes at the scale persisted before the pause, and a second resume is refused", func() {
		resumed, err := engine.ResumeEnvironment(ctx, scalePauseProject, ProbeEnvironment)
		must("step 6: resume", err)
		Expect(resumed.OperationID).ToNot(Equal(paused.OperationID), "step 6: the resume answered the pause's operation")
		must("step 6", WaitFor(ctx, fmt.Sprintf("the app serves again at %d replicas", persistedScale), scaleStepTimeout, stepPoll, func(ctx context.Context) (bool, string) {
			ok, state := apiState(ctx, func(s ScalingState) bool { return s.Replicas == persistedScale })
			if !ok {
				return false, "API: " + state
			}
			listed, err := engine.EnvironmentPauseState(ctx, scalePauseProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			if listed.Paused {
				return false, fmt.Sprintf("the API still lists the environment paused: %v", listed.States)
			}
			scale, err := sameDeployment(ctx)
			if err != nil {
				return false, err.Error()
			}
			chain, found, err := CanonicalScaledObject(ctx, kubectl, workload)
			if err != nil {
				return false, err.Error()
			}
			if found && chain.UID != chainUID {
				return false, fmt.Sprintf("the ScaledObject %s has UID %s, want %s, the one the pause annotated", chain.Name, chain.UID, chainUID)
			}
			return ResumedAt(scale, chain, found, persistedScale)
		}))

		_, err = engine.ResumeEnvironment(ctx, scalePauseProject, ProbeEnvironment)
		Expect(IsConflict(err, "ENVIRONMENT_NOT_PAUSED")).To(BeTrue(), "step 6: a resume of an environment that is not paused: got %v, want 409 ENVIRONMENT_NOT_PAUSED", err)
	})
})

// activeRelease waits until the active release is the one wanted names (by release id and build
// id), records its URL in url, and returns its id and when the API was seen reporting it.
func activeRelease(ctx context.Context, engine *Engine, step string, wanted func(id, buildID string) bool, url *string) (string, time.Time) {
	GinkgoHelper()
	var id string
	var at time.Time
	err := WaitFor(ctx, step, releaseTimeout, stepPoll, func(ctx context.Context) (bool, string) {
		status, err := engine.Status(ctx, scalePauseProject, ProbeEnvironment)
		if err != nil {
			return false, err.Error()
		}
		r := status.ActiveRelease
		if r == nil || !wanted(r.ID, r.BuildID) || !strings.EqualFold(r.Status, "ACTIVE") || status.URL == "" {
			return false, fmt.Sprintf("active release %+v", r)
		}
		id, at, *url = r.ID, time.Now(), strings.TrimRight(status.URL, "/")
		return true, ""
	})
	if err != nil {
		Fail(err.Error())
	}
	return id, at
}
