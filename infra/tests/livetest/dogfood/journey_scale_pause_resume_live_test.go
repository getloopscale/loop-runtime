// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Scale, pause and resume on a cell that delivers through its operator: the journey of the third
// slice of the operator delivery. A new account's team is pinned to cell-1 through the admin route
// (POST /api/v1/admin/tenants/pin, with the operator secret of the Secret loop-runtime-api-admin
// on core) before it has a project, so its environment is born there. The team moves to Pro the
// way a customer's does (UpgradeTeamToPro): starter allows 2 replicas and refuses min 0. Then:
//
//  1. it deploys v1 of the probe app;
//  2. it scales to 2 and 3. After each step the API reports that count, the active release is
//     still v1's, and the cell runs exactly that many ready pods of the same Deployment;
//  3. at 3 replicas it deploys v2 and rolls back. The rollback reactivates v1, the release v2
//     superseded, and the environment keeps the scale of 3, in the API and in Ready pods;
//  4. it scales back to 2;
//  5. it pauses (POST /pause, under an Idempotency-Key). The API lists the environment paused
//     with every component Paused, the canonical ScaledObject carries
//     autoscaling.keda.sh/paused-replicas "0", and no pod exists. For the whole of
//     pauseHoldWindow every request to the public URL gets 503 with Retry-After and
//     X-Loopscale-State: paused, and no pod comes up. The same pause sent again under the same
//     key answers the same operation and changes nothing;
//  6. it resumes. The annotation is gone from the same ScaledObject, the app serves at 2 again,
//     and a second resume answers 409;
//  7. it puts the app on HTTP at zero (min 0). The cell certifies the revision of that switch only
//     with the whole switch in place, before the Confirm: the canonical ScaledObject, the same
//     one, at a minimum of 0 with its HTTP trigger, and the InterceptorRoute that trigger counts.
//     A read the barrier record shows was made after the Confirm fails the step. Once it is idle at
//     zero, one request to the public URL gets v1's own answer within coldStartDeadline, with no
//     retry, and the pod that woke logged that request's marker.
//
// From step 2 to step 4 a RouteWatch asks the public URL for its version four times a second,
// and every request must be answered 200 by the version that is serving: an error or any other
// status fails the journey (JudgeRouteSwitch).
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
	// scalePauseBudget bounds the whole journey: two builds and releases, a rollback, four scale
	// steps, the pause and its hold, the resume, the idle period before zero and the cold start.
	scalePauseBudget = 55 * time.Minute
	// proUpgradeTimeout bounds the wait for the engine to enforce Pro after the payment.
	proUpgradeTimeout = 2 * time.Minute
	// scaleStepTimeout bounds one change of the replica count, the new pods ready included.
	scaleStepTimeout = 4 * time.Minute
	// pauseSettleTimeout bounds a pause from the API's answer to no pod left on the cell.
	pauseSettleTimeout = 3 * time.Minute
	// pauseHoldWindow is how long the journey watches a paused app, requesting its URL every
	// pausePokeInterval: long enough for KEDA to act on a request it should not have woken for.
	pauseHoldWindow   = 2 * time.Minute
	pausePokeInterval = 10 * time.Second
	// idleToZeroTimeout bounds the wait for an app with min 0 to reach zero: the product's
	// cooldown of 300 s (DefaultScaleToZeroCooldownSeconds in pkg/enforcement/scale.go; the
	// descriptor has no cooldown field), KEDA's polling and the pod's termination.
	idleToZeroTimeout = 8 * time.Minute
	// coldStartDeadline bounds the one request that wakes an app at zero.
	coldStartDeadline = 60 * time.Second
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
		v1, v2    string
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

	// deploy builds version, waits until its release is ACTIVE and returns the release id and
	// when the API was seen reporting it.
	deploy := func(step, version string) (string, time.Time) {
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
		must(step, WaitFor(ctx, "build "+buildID+" succeeds", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			build, err := engine.GetBuild(ctx, buildID)
			if err != nil {
				return false, err.Error()
			}
			if BuildOutcome(build.Status) == "failed" {
				Fail(fmt.Sprintf("%s: build %s ended %s: %s", step, buildID, build.Status, build.Error))
			}
			return BuildOutcome(build.Status) == "succeeded", "build status " + build.Status
		}))
		return activeRelease(ctx, engine, step+": the release of build "+buildID+" is ACTIVE", func(_, id string) bool { return id == buildID }, &appURL)
	}

	// watchFrom starts a watch of the public URL.
	watchFrom := func() *RouteWatch {
		return WatchRoute(ctx, env.HTTPClient, appURL, routeWatchInterval, routeRequestTimeout)
	}

	// judge keeps a watch going for the steady window after switchedAt, stops it and fails the
	// step on any request not answered 200 by from or to, or answered by from after switchedAt.
	judge := func(step string, watch *RouteWatch, from, to string, switchedAt time.Time) {
		GinkgoHelper()
		if wait := time.Until(switchedAt.Add(routeSteadyWindow)); wait > 0 {
			must(step+": keep watching", Pause(ctx, wait))
		}
		samples := watch.Stop()
		must(step, JudgeRouteSwitch(samples, from, to, switchedAt))
		By(fmt.Sprintf("%s: %s answered %d requests, none failed", step, appURL, len(samples)))
	}

	// scaleTo saves a fixed scale and waits until the API and the cell both run it.
	scaleTo := func(step string, replicas int) {
		GinkgoHelper()
		status, err := engine.ScaleAnswer(ctx, scalePauseProject, ProbeEnvironment, ProbeApp, replicas)
		must(step+fmt.Sprintf(": scale to %d", replicas), err)
		By(fmt.Sprintf("%s: scale to %d answered %q", step, replicas, status))
		must(step, WaitFor(ctx, fmt.Sprintf("the app serves at %d replicas", replicas), scaleStepTimeout, pollInterval, func(ctx context.Context) (bool, string) {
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
		must(step, WaitFor(ctx, fmt.Sprintf("the environment keeps the scale of %d", replicas), scaleStepTimeout, pollInterval, func(ctx context.Context) (bool, string) {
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

	BeforeAll(func() {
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
		v1, v2 = "scale-v1-"+run, "scale-v2-"+run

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

		upgrade, err := UpgradeTeamToPro(ctx, env, token, stripe, proUpgradeTimeout, pollInterval)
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
		v1Release, _ = deploy("step 1", v1)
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
		judge("step 2", watch, v1, v1, started)
	})

	It("step 3: a deploy and a rollback keep the changed scale, with no failed request", func() {
		watch := watchFrom()
		v2Release, switchedAt := deploy("step 3: deploy v2", v2)
		Expect(v2Release).ToNot(Equal(v1Release), "step 3: v2 has a release of its own")
		judge("step 3: deploy v2", watch, v1, v2, switchedAt)
		releaseID = v2Release
		keepsScale("step 3: v2", rollbackKeptScale)

		watch = watchFrom()
		reactivated, err := engine.Rollback(ctx, scalePauseProject, ProbeEnvironment)
		must("step 3: roll back", err)
		Expect(reactivated).To(Equal(v1Release),
			"step 3: the rollback target is the last release that was ACTIVE, v1's, which v2 superseded")
		_, switchedAt = activeRelease(ctx, engine, "step 3: release "+v1Release+" is ACTIVE again", func(id, _ string) bool { return id == v1Release }, &appURL)
		judge("step 3: roll back", watch, v2, v1, switchedAt)
		releaseID = v1Release
		keepsScale("step 3: the rollback", rollbackKeptScale)
	})

	It("step 4: scales back to 2 with no failed request", func() {
		watch := watchFrom()
		started := time.Now()
		scaleTo("step 4", persistedScale)
		judge("step 4", watch, v1, v1, started)
	})

	It("step 5: pauses with no pod left and a URL that answers paused without waking the app", func() {
		pauseKey = "scale-pause-" + run
		var err error
		paused, err = engine.PauseEnvironment(ctx, scalePauseProject, ProbeEnvironment, pauseKey)
		must("step 5: pause", err)
		Expect(paused.Status).To(Equal("pending"), "step 5: the pause answered %+v", paused)

		must("step 5", WaitFor(ctx, "the pause holds the app at zero", pauseSettleTimeout, pollInterval, func(ctx context.Context) (bool, string) {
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
	})

	It("step 6: resumes at the scale persisted before the pause, and a second resume is refused", func() {
		resumed, err := engine.ResumeEnvironment(ctx, scalePauseProject, ProbeEnvironment)
		must("step 6: resume", err)
		Expect(resumed.OperationID).ToNot(Equal(paused.OperationID), "step 6: the resume answered the pause's operation")
		must("step 6", WaitFor(ctx, fmt.Sprintf("the app serves again at %d replicas", persistedScale), scaleStepTimeout, pollInterval, func(ctx context.Context) (bool, string) {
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
		Expect(IsConflict(err)).To(BeTrue(), "step 6: a resume of an environment that is not paused: got %v, want 409", err)
	})

	It("step 7: wakes the app at zero on its first request", func() {
		before, err := ReadCellRelease(ctx, kubectl, workload.Cell, workload.Namespace)
		must("step 7: read the EnvironmentRelease before the switch", err)
		environmentUID, err := ReleaseEnvironmentUID(ctx, kubectl, workload.Cell, workload.Namespace)
		must("step 7: read the environment UID of the EnvironmentRelease", err)
		must("step 7: scale to zero", engine.ScaleToZero(ctx, scalePauseProject, ProbeEnvironment, ProbeApp, persistedScale))

		// The switch is a candidate revision under the workload root it shares with the confirmed
		// one, and it adds an object the confirmed revision lacks there (the InterceptorRoute). The
		// candidate is applied in full before it is certified, so once its revision is certified
		// the whole switch must be on the cell before any Confirm. The reads of the cell come
		// first and the barrier record last: confirmed revisions only grow, so a record that does
		// not yet name the revision confirmed proves the reads before it saw the candidate alone.
		// A record that already does fails the step, since what the cell held may have come from
		// the pass after the Confirm.
		var certified CellRelease
		must("step 7", WaitFor(ctx, fmt.Sprintf("the cell certifies a revision above %d", before.Revision), scaleStepTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			r, err := ReadCellRelease(ctx, kubectl, workload.Cell, workload.Namespace)
			if err != nil {
				return false, err.Error()
			}
			if r.Revision <= before.Revision || !r.Settled() {
				return false, fmt.Sprintf("release %+v", r)
			}
			certified = r
			return true, ""
		}))
		chain, found, err := CanonicalScaledObject(ctx, kubectl, workload)
		must("step 7: read the ScaledObject of the certified revision", err)
		routes, err := InterceptorRoutes(ctx, kubectl, workload)
		must("step 7: read the InterceptorRoutes of the certified revision", err)
		roots, err := ReadDeliveryRoots(ctx, kubectl, workload.Cell, environmentUID)
		must("step 7: read the barrier record after the reads of the cell", err)
		must(fmt.Sprintf("step 7: revision %d", certified.Revision), BeforeConfirm(certified.Revision, roots))
		switched, state := SwitchedToHTTPAtZero(chain, found, routes)
		Expect(switched).To(BeTrue(), "step 7: revision %d is certified without the whole switch to HTTP at zero: %s", certified.Revision, state)
		Expect(chain.UID).To(Equal(chainUID), "step 7: HTTP at zero replaced the ScaledObject instead of keeping the one scale chain")

		must("step 7", WaitFor(ctx, "the app is idle at zero", idleToZeroTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			ok, state := apiState(ctx, func(s ScalingState) bool { return s.Min == 0 && s.ScaledToZero })
			if !ok {
				return false, "API: " + state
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
				return false, fmt.Sprintf("the ScaledObject %s has UID %s, want %s: HTTP at zero keeps the one scale chain", chain.Name, chain.UID, chainUID)
			}
			return IdleAtZero(scale, chain, found)
		}))

		// /version, never /health: the interceptor answers /health for an app at zero itself.
		marker := run + "-wake"
		status, body, err := FirstRequest(ctx, env.HTTPClient, appURL+"/version?marker="+marker, coldStartDeadline)
		must("step 7", err)
		Expect(status).To(Equal(http.StatusOK), "step 7: the first request to the app at zero: %s", truncate(string(body), 300))
		Expect(string(body)).To(ContainSubstring(`"version":"`+v1+`"`), "step 7: the first request was not answered by v1 of the probe app")

		scale, err := sameDeployment(ctx)
		must("step 7: read the workload", err)
		Expect(scale.Pods).ToNot(BeEmpty(), "step 7: the app answered with no pod on the cell")
		logged, err := PodsThatLogged(ctx, kubectl, workload, scale.Pods, marker)
		must("step 7: read the logs", err)
		Expect(logged).To(HaveLen(1), "step 7: exactly one pod logged the first request's marker %s among %v", marker, scale.Pods)
	})
})

// activeRelease waits until the active release is the one wanted names (by release id and build
// id), records its URL in url, and returns its id and when the API was seen reporting it.
func activeRelease(ctx context.Context, engine *Engine, step string, wanted func(id, buildID string) bool, url *string) (string, time.Time) {
	GinkgoHelper()
	var id string
	var at time.Time
	err := WaitFor(ctx, step, releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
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
