// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Scale, pause and resume on a cell that delivers through its operator: the journey of the third
// slice of the operator delivery. A new account's team is pinned to cell-1 through the admin route
// (POST /api/v1/admin/tenants/pin, with the operator secret of the Secret loop-runtime-api-admin
// on core), deploys the probe app, and then:
//
//  1. scales it to 2, 3 and 2 replicas. After each step the API reports that count, the active
//     release is still the one the deploy made, and the cell runs exactly that many ready pods of
//     the same Deployment;
//  2. pauses it. The canonical ScaledObject carries autoscaling.keda.sh/paused-replicas "0", the
//     Deployment has no pod at all, and for the whole of pauseHoldWindow the public URL answers
//     nothing a running app would answer and no pod comes up;
//  3. resumes it. The pause annotation is gone from the same ScaledObject and the app serves at
//     the scale persisted before the pause, 2, from the same Deployment;
//  4. puts it on HTTP at zero (min 0). Once it is idle at zero, one request to the public URL
//     gets the app's own answer within coldStartDeadline, with no retry, and the pod that woke
//     logged that request's marker.
//
// Every wait has a named deadline, and the journey never deletes or edits a cell object itself.
// At the end, whatever happened, it deletes the project, asks for the team's deletion and deletes
// the account's identity.
//
// The pause and resume steps, and the plan the steps need (3 replicas and min 0 are refused on
// starter), call capabilities develop does not have yet: they fail with MissingCapability, which
// names the open question, until those land.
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
	// scalePauseCell is the cell that delivers through its operator on staging.
	scalePauseCell = "cell-1"
	// scalePauseProject is the account's one project.
	scalePauseProject = "scale-pause"
	// scalePauseBudget bounds the whole journey: a first build and release, three scale steps,
	// the pause and its hold, the resume, the idle period before zero and the cold start.
	scalePauseBudget = 55 * time.Minute
	// scaleStepTimeout bounds one change of the replica count, the new pods ready included.
	scaleStepTimeout = 4 * time.Minute
	// pauseSettleTimeout bounds a pause from the API's answer to no pod left on the cell.
	pauseSettleTimeout = 3 * time.Minute
	// pauseHoldWindow is how long the journey watches a paused app, requesting its URL every
	// pausePokeInterval: long enough for KEDA to act on a request it should not have woken for.
	pauseHoldWindow   = 2 * time.Minute
	pausePokeInterval = 10 * time.Second
	// idleToZeroTimeout bounds the wait for an app with min 0 to reach zero: the API's default
	// cooldown of 300 s (DefaultScaleToZeroCooldownSeconds in pkg/enforcement/scale.go), KEDA's
	// polling and the pod's termination.
	idleToZeroTimeout = 8 * time.Minute
	// coldStartDeadline bounds the one request that wakes an app at zero.
	coldStartDeadline = 60 * time.Second
	// probeHealthBody is what the probe app answers on /health (fixtures/env-probe/server.js).
	probeHealthBody = `"status":"ok"`
)

var _ = Describe("Scale, pause and resume on an operator cell", Label("live", "dogfood", "scale-pause-resume"), Ordered, func() {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		env        Env
		core       string
		engine     *Engine
		cleanup    []func(context.Context) error
		tenantID   string
		appURL     string
		releaseID  string
		workload   Workload
		chainUID   string
		runMarker  string
		kubectl    = Kubectl(HostKubectl)
		persisted  = 2
		scaleSteps = []int{2, 3, 2}
	)

	// apiState waits for the API to report the scale config want and the release of the deploy.
	apiState := func(ctx context.Context, want func(ScalingState) bool) (bool, string) {
		state, err := engine.Scaling(ctx, scalePauseProject, ProbeEnvironment)
		if err != nil {
			return false, err.Error()
		}
		if state.ActiveReleaseID != releaseID {
			return false, fmt.Sprintf("the active release is %q, want %s, the deploy's: a change of scale reuses the release", state.ActiveReleaseID, releaseID)
		}
		return want(state), state.String()
	}

	// sameDeployment reads the workload and fails when the Deployment is not the deploy's one.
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

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), scalePauseBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
		core = os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the admin secret and the Tenant are read on core", CoreContextEnv)
		apiBase := strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)
		operator, err := AdminServiceSecret(ctx, kubectl, core)
		Expect(err).ToNot(HaveOccurred())
		runMarker = fmt.Sprintf("scale-pause-%d", time.Now().UnixNano())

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

		tenantID, err = engine.CreateProject(ctx, scalePauseProject)
		Expect(err).ToNot(HaveOccurred())
		cleanup = append(cleanup,
			func(ctx context.Context) error { return engine.DeleteTenant(ctx, tenantID) },
			func(ctx context.Context) error { return engine.DeleteProject(ctx, scalePauseProject) })

		pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, scalePauseCell)
		Expect(err).ToNot(HaveOccurred())
		Expect(pinned.NewCell).To(Equal(scalePauseCell))
		placed, err := TenantCell(ctx, kubectl, core, tenantID)
		Expect(err).ToNot(HaveOccurred())
		Expect(placed).To(Equal(scalePauseCell), "the Tenant %s after the pin", tenantID)

		Expect(engine.PutTeamOnPlanForScale(ctx, tenantID)).To(Succeed(),
			"the steps need 3 replicas and min 0, which the starter plan of a new account refuses")
	})

	AfterAll(func() {
		if cancel != nil {
			cancel()
		}
		// A context of its own: the journey's may be spent, and a failed journey still removes
		// what it created. The project goes first, the identity last.
		removal, stop := context.WithTimeout(context.Background(), 2*time.Minute)
		defer stop()
		var failures []error
		for i := len(cleanup) - 1; i >= 0; i-- {
			if err := cleanup[i](removal); err != nil {
				failures = append(failures, err)
			}
		}
		Expect(errors.Join(failures...)).To(Succeed(), "remove what the journey created")
	})

	It("deploys the probe app on cell-1", func() {
		manifest, err := ProbeAppManifest(scalePauseProject)
		Expect(err).ToNot(HaveOccurred())
		bundle, err := ProbeAppBundle(scalePauseProject)
		Expect(err).ToNot(HaveOccurred())
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		Expect(err).ToNot(HaveOccurred())
		buildID, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": scalePauseProject, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
			}},
		})
		Expect(err).ToNot(HaveOccurred())

		var ended Build
		Expect(WaitFor(ctx, "build "+buildID+" ends", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			build, err := engine.GetBuild(ctx, buildID)
			if err != nil {
				return false, err.Error()
			}
			ended = build
			return BuildOutcome(build.Status) != "running", "build status " + build.Status
		})).To(Succeed())
		Expect(BuildOutcome(ended.Status)).To(Equal("succeeded"), "build %s: %s", buildID, ended.Error)

		Expect(WaitFor(ctx, "the release of build "+buildID+" is ACTIVE and serves /health", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, scalePauseProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			release := status.ActiveRelease
			if release == nil || release.BuildID != buildID || !strings.EqualFold(release.Status, "ACTIVE") || status.URL == "" {
				return false, fmt.Sprintf("active release %+v", release)
			}
			releaseID, appURL = release.ID, strings.TrimRight(status.URL, "/")
			code, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return false, err.Error()
			}
			return code == http.StatusOK, fmt.Sprintf("GET %s/health: HTTP %d", appURL, code)
		})).To(Succeed())

		workload, err = TenantDeployment(ctx, kubectl, scalePauseCell, tenantID, ProbeApp)
		Expect(err).ToNot(HaveOccurred())
		By("the app runs as " + workload.String())
	})

	It("scales to 2, 3 and 2 replicas on the same release and the same Deployment", func() {
		for _, replicas := range scaleSteps {
			status, err := engine.ScaleAnswer(ctx, scalePauseProject, ProbeEnvironment, ProbeApp, replicas)
			Expect(err).ToNot(HaveOccurred(), "scale to %d", replicas)
			By(fmt.Sprintf("scale to %d answered %q", replicas, status))
			step := fmt.Sprintf("the app serves at %d replicas", replicas)
			Expect(WaitFor(ctx, step, scaleStepTimeout, pollInterval, func(ctx context.Context) (bool, string) {
				ok, state := apiState(ctx, func(s ScalingState) bool { return s.Replicas == replicas })
				if !ok {
					return false, "API: " + state
				}
				scale, err := sameDeployment(ctx)
				if err != nil {
					return false, err.Error()
				}
				return ServingAt(scale, replicas)
			})).To(Succeed())
		}
	})

	It("pauses with no pod left and a URL that does not wake the app", func() {
		Expect(engine.PauseEnvironment(ctx, scalePauseProject, ProbeEnvironment)).To(Succeed())
		Expect(WaitFor(ctx, "the pause holds the app at zero", pauseSettleTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			// The scale persisted before the pause stays the API's config: the resume restores it.
			ok, state := apiState(ctx, func(s ScalingState) bool { return s.Replicas == persisted })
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
			chainUID = chain.UID
			return PausedAtZero(scale, chain, found)
		})).To(Succeed())

		statuses, err := HoldAtZero(ctx, "the paused app stays at zero", pauseHoldWindow, pausePokeInterval, sameDeployment,
			func(ctx context.Context) (int, error) {
				return CallApp(ctx, env.HTTPClient, appURL, "/health?marker="+runMarker+"-paused")
			})
		Expect(err).ToNot(HaveOccurred())
		By(fmt.Sprintf("the paused URL answered %v", statuses))
	})

	It("resumes at the scale persisted before the pause", func() {
		Expect(engine.ResumeEnvironment(ctx, scalePauseProject, ProbeEnvironment)).To(Succeed())
		Expect(WaitFor(ctx, fmt.Sprintf("the app serves again at %d replicas", persisted), scaleStepTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			ok, state := apiState(ctx, func(s ScalingState) bool { return s.Replicas == persisted })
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
				return false, fmt.Sprintf("the ScaledObject %s has UID %s, want %s, the one the pause annotated", chain.Name, chain.UID, chainUID)
			}
			return ResumedAt(scale, chain, found, persisted)
		})).To(Succeed())
	})

	It("wakes the app at zero on its first request", func() {
		Expect(engine.ScaleToZero(ctx, scalePauseProject, ProbeEnvironment, ProbeApp, persisted)).To(Succeed())
		Expect(WaitFor(ctx, "the app is idle at zero", idleToZeroTimeout, pollInterval, func(ctx context.Context) (bool, string) {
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
		})).To(Succeed())

		marker := runMarker + "-wake"
		status, body, err := FirstRequest(ctx, env.HTTPClient, appURL+"/health?marker="+marker, coldStartDeadline)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK), "the first request to the app at zero: %s", truncate(string(body), 300))
		Expect(string(body)).To(ContainSubstring(probeHealthBody), "the first request was not answered by the probe app")

		scale, err := sameDeployment(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(scale.Pods).ToNot(BeEmpty(), "the app answered with no pod on the cell")
		logged, err := PodsThatLogged(ctx, kubectl, workload, scale.Pods, marker)
		Expect(err).ToNot(HaveOccurred())
		Expect(logged).To(HaveLen(1), "exactly one pod logged the first request's marker %s among %v", marker, scale.Pods)
	})
})
