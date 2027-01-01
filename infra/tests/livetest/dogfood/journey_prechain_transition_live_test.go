// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// An environment of cell-1 confirmed before the permanent scale chain, carried onto it. The
// scale-pause-resume journey signs up after the platform renders the chain, so its first
// revision already has the canonical ScaledObject; this journey proves the revisions that are
// on cell-1 from before: a Deployment with replicas the API fixed and no ScaledObject, which
// the first deploy on the chain must take over without a replica going away.
//
// It spans a platform roll, so no validate round runs it (no journey group names its label):
// whoever rolls the platform runs it by hand, on a platform that does not render the chain
// yet, and rolls the platform while step 2 waits.
//
//  1. On the platform before the chain, a new account pinned to cell-1 (as in
//     scale-pause-resume) deploys v1 of the probe app at the replicas the render gives it:
//     before the chain the API scales an operator cell's environment through no path (the
//     scale is saved and answered 503), so that count is what the environments from before
//     the chain run, and it is the floor of the watch. The cell runs that many Ready pods of
//     one Deployment and no ScaledObject targets it: an environment born on the chain fails
//     the step, since it would prove nothing.
//  2. It waits until the file named by LOOP_RUNTIME_DOGFOOD_PRECHAIN_ROLLED_MARKER exists:
//     whoever rolls the platform creates it once the new API and cell operator run. From the
//     start of the step a ReplicaWatch reads the Deployment twice a second, so the new
//     operator's first pass over the confirmed revision is judged too.
//  3. It deploys v1's source again. The API reuses v1's image (RedeployedTheSameImage), so the
//     new revision differs from the confirmed one only by the scale chain. That is a change of
//     the workload's content, so the revision gets a workload root of its own: a second
//     Deployment starts beside the first, and the cell retires the first once it confirms the
//     revision. Its release becomes ACTIVE, one Deployment of the app is left, the canonical
//     ScaledObject targets it, and it runs the floor; the watch goes on for retirementWindow
//     after that, while the candidate is confirmed and the old revision retired.
//  4. It rolls back to the first release. The API renders it with the environment's
//     configuration of now, so the rollback is a revision on the chain too; the same checks
//     hold.
//
// In step 2 the ReplicaWatch reads the Deployment, which must stay the same one; from step 3
// it reads the app's Ready pods across its instances (AppScale). It must never see fewer Ready
// replicas than the floor, another Deployment in step 2, or a failed read (JudgeReplicaFloor),
// and from step 3 a RouteWatch must see every request answered 200 with v1's marker
// (JudgeRouteSwitch).
//
// Not covered here: the abandonment of a chain revision that shares the workload root of a
// confirmed revision from before the chain, after the HPA moved its scale. No public call
// gives up such a candidate on demand; the envtest
// TestARestoreFromTheScaleChainToTheRevisionBeforeIt (operators/internal/releaseapply) proves
// that path.
//
// At the end, whatever happened, it deletes the project, asks for the team's deletion and
// deletes the account's identity.
//
// Run it as a dev round of the staging host with no component, so the journey runs from the
// commit under test against the images staging runs, and set DEV_LOOP_JOURNEY_SECONDS, since no
// group records its time:
//
//	LOOP_RUNTIME_DOGFOOD_PRECHAIN_ROLLED_MARKER=/run/prechain-rolled DEV_LOOP_JOURNEY_SECONDS=1800 \
//	  infra/staging/dev-loop.sh <sha> prechain-transition
//
// and, while step 2 waits, roll the platform (a dev round with --keep on the API and the cell
// operator) and then create the marker. validate.sh gives a journey group 30 minutes of
// go test, so the budget below leaves the cleanup its 3 minutes inside them.
package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// prechainProject is the account's one project; the screens- prefix marks what a round
	// creates and removes through the API.
	prechainProject = "screens-prechain"
	// PrechainRolledMarkerEnv names the file whose existence says the platform rolled.
	PrechainRolledMarkerEnv = "LOOP_RUNTIME_DOGFOOD_PRECHAIN_ROLLED_MARKER"
	// prechainBudget bounds the whole journey: the seed, the roll it waits for and two
	// revisions on the chain. With the cleanup's 3 minutes it stays under the 30 minutes
	// validate.sh gives a journey group's go test, past which nothing would be cleaned up.
	prechainBudget = 26 * time.Minute
	// rollTimeout bounds the wait for the platform roll of step 2, done by hand: a dev round
	// on the API and the cell operator, with its images already published.
	rollTimeout = 12 * time.Minute
	// rollPoll is how often step 2 looks for the marker.
	rollPoll = 5 * time.Second
	// replicaWatchInterval is how often the ReplicaWatch reads the Deployment.
	replicaWatchInterval = 500 * time.Millisecond
	// retirementWindow is how long the watch goes on after a release is ACTIVE: the confirmation
	// and the retirement of the revision before it follow within a few passes of the operator.
	retirementWindow = 90 * time.Second
	// prechainStepTimeout bounds the wait for a revision's checks once its release is ACTIVE.
	prechainStepTimeout = 4 * time.Minute
	// prechainPoll is how often a step reads the API and the cell.
	prechainPoll = 2 * time.Second
)

var _ = Describe("An environment confirmed before the scale chain, carried onto it", Label("live", "dogfood", "prechain-transition"), Ordered, func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      Env
		engine   *Engine
		cleanup  []func(context.Context) error
		tenantID string
		appURL   string
		v1       string
		v1Build  Build
		v1Rel    string
		workload Workload
		replicas *ReplicaWatch
		// floor is what the confirmed revision from before the chain runs, in Ready replicas.
		floor   int
		kubectl = Kubectl(HostKubectl)
	)

	must := func(step string, err error) {
		GinkgoHelper()
		if err != nil {
			Fail(step + ": " + err.Error())
		}
	}

	active := func(step string, wanted func(id, buildID string) bool) (string, time.Time) {
		GinkgoHelper()
		var id string
		var at time.Time
		must(step, WaitFor(ctx, step, releaseTimeout, prechainPoll, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, prechainProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			r := status.ActiveRelease
			if r == nil || !wanted(r.ID, r.BuildID) || !strings.EqualFold(r.Status, "ACTIVE") || status.URL == "" {
				return false, fmt.Sprintf("active release %+v", r)
			}
			id, at, appURL = r.ID, time.Now(), strings.TrimRight(status.URL, "/")
			return true, ""
		}))
		return id, at
	}

	deploy := func(step string) (string, time.Time, Build) {
		GinkgoHelper()
		manifest, err := ProbeAppManifest(prechainProject)
		must(step+": the manifest", err)
		bundle, err := VersionedProbeAppBundle(prechainProject, v1)
		must(step+": the bundle", err)
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		must(step+": upload the source", err)
		buildID, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": prechainProject, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
			}},
		})
		must(step+": submit the build", err)
		var build Build
		must(step, WaitFor(ctx, "build "+buildID+" succeeds", buildTimeout, prechainPoll, func(ctx context.Context) (bool, string) {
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
		id, at := active(step+": the release of build "+buildID+" is ACTIVE", func(_, id string) bool { return id == buildID })
		return id, at, build
	}

	readWorkload := func(ctx context.Context) (WorkloadScale, error) { return ReadWorkloadScale(ctx, kubectl, workload) }
	readApp := func(ctx context.Context) (WorkloadScale, error) {
		return AppScale(ctx, kubectl, operatorDeliveryCell, workload.Namespace, ProbeApp)
	}

	// onTheChain waits until the app runs one Deployment, the canonical ScaledObject targets it,
	// and it serves the floor. The API reports no scaling for an environment nobody scaled, so
	// the cell is what says the revision runs on the chain; the caller checked the release is
	// ACTIVE. The Deployment found becomes workload, which the failure report reads.
	onTheChain := func(step string) {
		GinkgoHelper()
		must(step, WaitFor(ctx, "the revision runs on the scale chain", prechainStepTimeout, prechainPoll, func(ctx context.Context) (bool, string) {
			found, err := TenantDeployment(ctx, kubectl, operatorDeliveryCell, tenantID, ProbeApp)
			if err != nil {
				return false, err.Error()
			}
			workload = found
			chain, ok, err := CanonicalScaledObject(ctx, kubectl, found)
			if err != nil {
				return false, err.Error()
			}
			if !ok {
				return false, "no ScaledObject targets " + found.String()
			}
			scale, err := ReadWorkloadScale(ctx, kubectl, found)
			if err != nil {
				return false, err.Error()
			}
			serving, why := ServingAt(scale, floor)
			return serving, why + "; " + chain.String() + " on " + found.String()
		}))
	}

	// hold keeps the watches going for retirementWindow, so the confirmation and the retirement
	// that follow an ACTIVE release are judged too.
	hold := func(step string) {
		GinkgoHelper()
		By(fmt.Sprintf("%s: watching for %s more while the revision before it retires", step, retirementWindow))
		select {
		case <-ctx.Done():
			Fail(step + ": the journey's budget ran out during the retirement window")
		case <-time.After(retirementWindow):
		}
	}

	AfterEach(func() {
		report := CurrentSpecReport()
		AddReportEntry("step time", fmt.Sprintf("prechain-transition: %s took %.0f s", report.LeafNodeText, time.Since(report.StartTime).Seconds()), ReportEntryVisibilityAlways)
		if report.Failed() && workload.Namespace != "" {
			// The cleanup deletes the namespace, and with it what the cell said about the
			// revision: the failure keeps it.
			read, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			AddReportEntry("cell state", cellState(read, kubectl, workload), ReportEntryVisibilityFailureOrVerbose)
		}
	})

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), prechainBudget)
		env = DefaultEnv()
		Expect(os.Getenv(PrechainRolledMarkerEnv)).ToNot(BeEmpty(), "set %s: step 2 waits for that file, created once the platform rolled", PrechainRolledMarkerEnv)
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
		core := os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the admin secret and the Tenant are read on core", CoreContextEnv)
		apiBase := strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)
		operator, err := AdminServiceSecret(ctx, kubectl, core)
		Expect(err).ToNot(HaveOccurred())
		v1 = fmt.Sprintf("prechain-v1-%d", time.Now().UnixNano())

		email := SinkAddress("prechain", time.Now())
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

		tenantID = claimTenant(tokenClaims(token))
		Expect(tenantID).ToNot(BeEmpty(), "the access token names no team")
		cleanup = append(cleanup, func(ctx context.Context) error { return engine.DeleteTenant(ctx, tenantID) })
		pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, operatorDeliveryCell)
		Expect(err).ToNot(HaveOccurred())
		Expect(pinned.NewCell).To(Equal(operatorDeliveryCell))

		team, err := engine.CreateProject(ctx, prechainProject)
		Expect(err).ToNot(HaveOccurred())
		Expect(team).To(Equal(tenantID), "the project was created in another team than the one pinned")
		cleanup = append(cleanup, func(ctx context.Context) error { return engine.DeleteProject(ctx, prechainProject) })
		placed, err := TenantCell(ctx, kubectl, core, tenantID)
		Expect(err).ToNot(HaveOccurred())
		Expect(placed).To(Equal(operatorDeliveryCell), "the Tenant %s after the pin", tenantID)
	})

	AfterAll(func() {
		if replicas != nil {
			replicas.Stop()
		}
		if cancel != nil {
			cancel()
		}
		removal, stop := context.WithTimeout(context.Background(), 3*time.Minute)
		defer stop()
		var failures []error
		for i := len(cleanup) - 1; i >= 0; i-- {
			if err := cleanup[i](removal); err != nil {
				failures = append(failures, err)
			}
		}
		Expect(ReportCleanupFailures(os.Stderr, "prechain-transition", failures)).To(Succeed(), "remove what the journey created")
	})

	It("step 1: before the chain, deploys v1 on cell-1 with no ScaledObject and records its replicas as the floor", func() {
		v1Rel, _, v1Build = deploy("step 1")
		must("step 1", WaitFor(ctx, "the app runs every replica it asks for", prechainStepTimeout, prechainPoll, func(ctx context.Context) (bool, string) {
			found, err := TenantDeployment(ctx, kubectl, operatorDeliveryCell, tenantID, ProbeApp)
			if err != nil {
				return false, err.Error()
			}
			workload = found
			scale, err := readWorkload(ctx)
			if err != nil {
				return false, err.Error()
			}
			if scale.Desired < 1 {
				return false, "the Deployment asks for no replica: " + scale.String()
			}
			floor = scale.Desired
			return ServingAt(scale, scale.Desired)
		}))
		chain, found, err := CanonicalScaledObject(ctx, kubectl, workload)
		must("step 1: read the ScaledObjects", err)
		Expect(found).To(BeFalse(), "step 1: %s already has the scale chain (%s): the platform renders it, so the seed ran after the roll and proves nothing", workload, chain)
		By(fmt.Sprintf("step 1: the app runs as %s at %d ready replicas with no ScaledObject", workload, floor))
	})

	It("step 2: keeps the confirmed revision at its replicas while the platform rolls onto the chain", func() {
		replicas = WatchReplicas(ctx, readWorkload, replicaWatchInterval)
		marker := os.Getenv(PrechainRolledMarkerEnv)
		By(fmt.Sprintf("step 2: roll the platform onto the scale chain, then create %s", marker))
		must("step 2", WaitFor(ctx, "the platform rolled ("+marker+" exists)", rollTimeout, rollPoll, func(context.Context) (bool, string) {
			_, err := os.Stat(marker)
			if err != nil {
				return false, err.Error()
			}
			return true, ""
		}))
		samples := replicas.Stop()
		must("step 2: the roll", JudgeReplicaFloor(samples, workload.UID, floor))
		By(fmt.Sprintf("step 2: %d reads across the roll, none below %d ready", len(samples), floor))
		replicas = WatchReplicas(ctx, readApp, replicaWatchInterval)
	})

	It("step 3: a deploy takes the chain, never below the floor, with no failed request", func() {
		route := WatchRoute(ctx, env.HTTPClient, appURL, routeWatchInterval, routeRequestTimeout)
		v2Rel, switchedAt, v2Build := deploy("step 3")
		Expect(v2Rel).ToNot(Equal(v1Rel), "step 3: the deploy has a release of its own")
		must("step 3", RedeployedTheSameImage(v1Build, v2Build, ProbeApp))
		onTheChain("step 3")
		hold("step 3")
		must("step 3", JudgeRouteSwitch(route.Stop(), v1, v1, switchedAt))
		samples := replicas.Stop()
		must("step 3", JudgeReplicaFloor(samples, AppScaleID(workload.Namespace, ProbeApp), floor))
		By(fmt.Sprintf("step 3: %d reads, none below %d ready, now on %s", len(samples), floor, workload))
		replicas = WatchReplicas(ctx, readApp, replicaWatchInterval)
	})

	It("step 4: a rollback to the release from before the chain stays on it, never below the floor, with no failed request", func() {
		route := WatchRoute(ctx, env.HTTPClient, appURL, routeWatchInterval, routeRequestTimeout)
		reactivated, err := engine.Rollback(ctx, prechainProject, ProbeEnvironment)
		must("step 4: roll back", err)
		Expect(reactivated).To(Equal(v1Rel), "step 4: the rollback target is v1's release")
		_, switchedAt := active("step 4: release "+v1Rel+" is ACTIVE again", func(id, _ string) bool { return id == v1Rel })
		onTheChain("step 4")
		hold("step 4")
		must("step 4", JudgeRouteSwitch(route.Stop(), v1, v1, switchedAt))
		samples := replicas.Stop()
		replicas = nil
		must("step 4", JudgeReplicaFloor(samples, AppScaleID(workload.Namespace, ProbeApp), floor))
		By(fmt.Sprintf("step 4: %d reads, none below %d ready, on %s", len(samples), floor, workload))
	})
})
