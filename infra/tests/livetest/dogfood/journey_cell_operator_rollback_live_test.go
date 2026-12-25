// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Cell operator rollback: the second deploy, a deploy that must not activate and a rollback,
// on an environment the cell operator delivers, the way a user goes through them. It proves
// slice 1 of the delivery through the cell operator:
//
//	step 1  a new account's team, pinned to the operator's cell through the admin route,
//	        deploys v1 of the probe app; the release is ACTIVE, the public URL answers v1,
//	        the cell's EnvironmentRelease is Ready at its own revision and 2 pods are Ready
//	step 2  the app's scale is saved at 1 and a custom domain of the journey's own is added
//	        and verified, so the next revision carries both
//	step 3  v2, another source and so another image, is deployed while a watch asks the
//	        public URL for its version every routeWatchInterval: not one request fails or
//	        answers 5xx, v1 stops answering within routeSwitchSettle of v2 being ACTIVE, the
//	        cell's revision grows and is Ready, 1 pod is Ready, and the domain serves v2
//	        over HTTPS
//	step 4  a deploy whose declared healthcheck the app does not serve (its pods never get
//	        Ready, as with the e2e fixture rollout-bad-health) ends with its deploy failed
//	        and never active: the public URL and the domain answer v2 alone the whole time,
//	        v2 stays the active release, and 1 pod is Ready
//	step 5  a rollback brings v1's own release back: it is ACTIVE, the URL and the domain
//	        move from v2 to v1 without a failed request, and the saved scale and the domain
//	        stay (#625)
//
// The tenant is the journey's own, created for the run: a tenant of the GitOps path pinned to
// the operator's cell would get the namespace label the write barrier selects.
//
// What it leaves: the delivery through the operator deletes nothing until slice 2, so the
// project, the team and their environment stay on the cell until the 06:00 UTC rebuild. The
// journey removes only its custom domain, since the next run attaches the same one, and its
// identity.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=cell-operator-rollback
package dogfood

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// cellOperatorRollbackProject is each account's one project.
	cellOperatorRollbackProject = "operator-rollback"
	// operatorDeliveryCell is the cell staging delivers through the cell operator
	// (cells[].delivery in infra/helmfile/environments/staging.yaml, #1633).
	operatorDeliveryCell = "cell-1"
	// cellOperatorRollbackBudget bounds the journey inside the 30 minutes of its group: three
	// builds, one of them a first build, a deploy that runs to its progress deadline, a
	// certificate and a rollback.
	cellOperatorRollbackBudget = 28 * time.Minute

	// routeWatchInterval is how often a watch asks a route for its version: four requests a
	// second, far below the cells' rate limit of 100 a second from one client.
	routeWatchInterval = 250 * time.Millisecond
	// routeRequestTimeout is what one request of a watch is given; past it the request counts
	// as failed, as a visitor's would.
	routeRequestTimeout = 10 * time.Second
	// routeSwitchSettle is how long after the API reports a release ACTIVE the old version may
	// still answer: the router's reload and the old pods' preStop sleep of 5 seconds.
	routeSwitchSettle = 30 * time.Second
	// routeSteadyWindow is how long a watch goes on after the settle, so the new version is
	// seen answering alone.
	routeSteadyWindow = 30 * time.Second

	// rollbackScale is the replica count step 2 saves. A build that declares none runs 2.
	rollbackScale  = 1
	defaultReplica = 2

	// badDeployHealthcheck is the healthcheck the deploy of step 4 declares, which the probe
	// app does not serve.
	badDeployHealthcheck = "/ready"
	// badDeployTimeout covers the release's progress deadline (210 seconds in the snapshot),
	// the API's decision and the next pass of its worker.
	badDeployTimeout = 8 * time.Minute
	// cellReleaseTimeout is how long the cell is given to report a revision Ready, and the
	// app's pods to match the scale, after the API reports the release ACTIVE.
	cellReleaseTimeout = 3 * time.Minute
)

var _ = Describe("Cell operator rollback", Ordered, Label("live", "dogfood", "cell-operator-rollback"), func() {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		env        Env
		engine     *Engine
		core       string
		identityID string
		tenantID   string
		namespace  string
		domain     CustomDomainSetup
		domainUsed bool
		run        string
		appURL     string
		// The versions of the run, and what step 1 and step 3 activated.
		v1, v2, bad          string
		v1Release, v2Release string
		revision             int64
	)

	must := func(step string, err error) {
		GinkgoHelper()
		if err == nil {
			return
		}
		if step == "" { // a wait already names its step
			Fail(err.Error())
		}
		Fail(fmt.Sprintf("%s: %v", step, err))
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), cellOperatorRollbackBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
		core = os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the admin secret and the tenant are read on core", CoreContextEnv)
		apiBase := strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)
		Expect(CellContexts()).To(ContainElement(operatorDeliveryCell), "%s must name %s", CellContextsEnv, operatorDeliveryCell)
		var err error
		domain, err = RollbackDomainFromEnv()
		must("set up", err)

		run = fmt.Sprintf("%x", time.Now().UnixNano())
		v1, v2, bad = "v1-"+run, "v2-"+run, "bad-"+run

		email := SinkAddress("operator-rollback", time.Now())
		password, err := NewPassword()
		must("set up: a password", err)
		browser, answer, err := SignUp(ctx, env, email, password)
		must("set up: sign up", err)
		Expect(answer.Status).To(Equal(http.StatusOK), "set up: registration answered %s", truncate(string(answer.Body), 300))
		identityID, err = browser.IdentityID(ctx, env)
		must("set up: read the new identity", err)
		exchanged, err := browser.ExchangeSession(ctx, env)
		must("set up: exchange the session", err)
		token, _ := exchanged.JSON()["access_token"].(string)
		Expect(exchanged.Status == http.StatusOK && token != "").To(BeTrue(), "set up: the session was not exchanged for a token (HTTP %d)", exchanged.Status)
		engine = NewEngine(env, token)

		tenantID, err = engine.CreateProject(ctx, cellOperatorRollbackProject)
		must("set up: create the project", err)
		operator, err := AdminServiceSecret(ctx, HostKubectl, core)
		must("set up: read the admin secret", err)
		pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, operatorDeliveryCell)
		must("set up: pin the team", err)
		Expect(pinned.NewCell).To(Equal(operatorDeliveryCell), "set up: the pin of team %s", tenantID)
		placed, err := TenantCell(ctx, HostKubectl, core, tenantID)
		must("set up: read the Tenant", err)
		Expect(placed).To(Equal(operatorDeliveryCell), "set up: the Tenant %s names its cell", tenantID)
		namespace = TenantNamespace(tenantID, cellOperatorRollbackProject, ProbeEnvironment)
		By(fmt.Sprintf("team %s on %s, run %s", tenantID, operatorDeliveryCell, run))
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent.
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Minute)
		defer stop()
		var failures []error
		if domainUsed && engine != nil {
			if err := engine.DeleteDomain(cleanup, domain.Domain); err != nil && !IsNotFound(err) {
				failures = append(failures, fmt.Errorf("remove the domain %s: %w", domain.Domain, err))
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
		Expect(errors.Join(failures...)).ToNot(HaveOccurred(), "clean up")
	})

	// build uploads a version of the probe app and builds it, declaring healthcheck when it is
	// not empty, and returns the build once it succeeded.
	build := func(step, version, healthcheck string) string {
		GinkgoHelper()
		manifest, err := ProbeAppManifest(cellOperatorRollbackProject)
		must(step+": the manifest", err)
		bundle, err := VersionedProbeAppBundle(cellOperatorRollbackProject, version)
		must(step+": the bundle", err)
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		must(step+": upload the source", err)
		app := map[string]any{"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js"}
		if healthcheck != "" {
			app["healthcheck"] = healthcheck
		}
		id, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": cellOperatorRollbackProject, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{app},
		})
		must(step+": submit the build", err)
		must("", WaitFor(ctx, step+": build "+id+" succeeds", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			b, err := engine.GetBuild(ctx, id)
			if err != nil {
				return false, err.Error()
			}
			if BuildOutcome(b.Status) == "failed" {
				Fail(fmt.Sprintf("%s: build %s ended %s: %s", step, id, b.Status, b.Error))
			}
			return BuildOutcome(b.Status) == "succeeded", "build status " + b.Status
		}))
		return id
	}

	// activeOf waits until the active release is the one wanted names (a build or a release
	// id) and returns that release's id and when the API was seen reporting it.
	activeOf := func(step string, wanted func(id, buildID string) bool) (string, time.Time) {
		GinkgoHelper()
		var id string
		var at time.Time
		must("", WaitFor(ctx, step, releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, cellOperatorRollbackProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			r := status.ActiveRelease
			if r == nil || !wanted(r.ID, r.BuildID) || !strings.EqualFold(r.Status, "ACTIVE") || status.URL == "" {
				return false, fmt.Sprintf("active release %+v, sync %s", r, status.SyncStatus)
			}
			id, at, appURL = r.ID, time.Now(), status.URL
			return true, ""
		}))
		return id, at
	}

	// cellSettles waits until the cell's release is Ready at a revision above the last one
	// seen and the app runs replicas Ready pods, and records that revision.
	cellSettles := func(step string, replicas int) {
		GinkgoHelper()
		must("", WaitFor(ctx, step+": the EnvironmentRelease on "+operatorDeliveryCell+" is Ready above revision "+fmt.Sprint(revision)+" with "+fmt.Sprint(replicas)+" Ready pods", cellReleaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			r, err := ReadCellRelease(ctx, HostKubectl, operatorDeliveryCell, namespace)
			if err != nil {
				return false, err.Error()
			}
			if !r.Settled() || r.Revision <= revision {
				return false, fmt.Sprintf("release %+v", r)
			}
			ready, err := ReadyAppPods(ctx, HostKubectl, operatorDeliveryCell, namespace, ProbeApp)
			if err != nil {
				return false, err.Error()
			}
			if ready != replicas {
				return false, fmt.Sprintf("release %+v, %d Ready pods", r, ready)
			}
			revision = r.Revision
			return true, ""
		}))
	}

	// serves waits until target answers version on GET /version.
	serves := func(step, target, version string, timeout time.Duration) {
		GinkgoHelper()
		must("", WaitFor(ctx, step+": "+target+" answers "+version, timeout, pollInterval, func(ctx context.Context) (bool, string) {
			s := askVersion(ctx, env.HTTPClient, strings.TrimRight(target, "/")+"/version", routeRequestTimeout)
			return s.Status == http.StatusOK && s.Version == version, fmt.Sprintf("HTTP %d, version %q %s", s.Status, s.Version, s.Problem)
		}))
	}

	// watch starts a watch of each target.
	watch := func(targets ...string) []*RouteWatch {
		watches := make([]*RouteWatch, 0, len(targets))
		for _, t := range targets {
			watches = append(watches, WatchRoute(ctx, env.HTTPClient, t, routeWatchInterval, routeRequestTimeout))
		}
		return watches
	}

	// judge keeps the watches going through the settle and the steady window after
	// switchedAt, stops them and judges each.
	judge := func(step string, targets []string, watches []*RouteWatch, from, to string, switchedAt time.Time, settle time.Duration) {
		GinkgoHelper()
		if wait := time.Until(switchedAt.Add(settle + routeSteadyWindow)); wait > 0 {
			must(step+": keep watching", Pause(ctx, wait))
		}
		var problems []error
		for i, w := range watches {
			samples := w.Stop()
			if err := JudgeRouteSwitch(samples, from, to, switchedAt, settle); err != nil {
				problems = append(problems, fmt.Errorf("%s: %w", targets[i], err))
			} else {
				By(fmt.Sprintf("%s: %s answered %d requests, none failed", step, targets[i], len(samples)))
			}
		}
		must(step, errors.Join(problems...))
	}

	It("step 1: deploys v1 on the operator's cell", func() {
		id := build("step 1", v1, "")
		v1Release, _ = activeOf("step 1: the release of build "+id+" is ACTIVE", func(_, buildID string) bool { return buildID == id })
		serves("step 1", appURL, v1, releaseTimeout)
		cellSettles("step 1", defaultReplica)
	})

	It("step 2: saves a scale and adds a custom domain for the next revision", func() {
		Expect(v1Release).ToNot(BeEmpty(), "step 2 needs the release of step 1")
		must("step 2: save the scale", engine.Scale(ctx, cellOperatorRollbackProject, ProbeEnvironment, ProbeApp, rollbackScale))

		if _, err := engine.GetDomain(ctx, domain.Domain); err == nil {
			Fail("step 2: " + domain.Domain + " is attached already; a run before did not remove it")
		} else if !IsNotFound(err) {
			must("step 2: read "+domain.Domain, err)
		}
		created, err := engine.AddDomain(ctx, domain.Domain, cellOperatorRollbackProject, ProbeApp, ProbeEnvironment)
		must("step 2: add "+domain.Domain, err)
		domainUsed = true
		Expect(created.Verification).ToNot(BeNil(), "step 2: the API names no verification record for "+domain.Domain)
		visitor := &http.Client{Timeout: 60 * time.Second}
		dns := DNSZone{BaseURL: CloudflareAPI, Client: visitor, Zone: domain.Zone, TokenFile: domain.TokenFile}
		must("step 2: write the verification record", dns.SetTXTRecord(ctx, domain.Record, created.Verification.TXTValue))
		must("", WaitFor(ctx, "step 2: DNS answers the verification record at "+created.Verification.TXTName, dnsTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			found, err := TXTAnswers(ctx, created.Verification.TXTName, created.Verification.TXTValue)
			if err != nil {
				return false, err.Error()
			}
			return found, "the lookup does not answer this run's value yet"
		}))
		must("", WaitFor(ctx, "step 2: the API verifies "+domain.Domain, verifyTimeout, verifyInterval, func(ctx context.Context) (bool, string) {
			verified, err := engine.VerifyDomain(ctx, domain.Domain)
			if err != nil {
				return false, err.Error()
			}
			return verified.Status != "pending_verification", "status " + verified.Status + ": " + verified.VerificationError
		}))
	})

	It("step 3: deploys v2 with no failed request and serves it with the saved scale and the domain", func() {
		Expect(domainUsed).To(BeTrue(), "step 3 needs the domain of step 2")
		targets := []string{appURL}
		watches := watch(targets...)
		id := build("step 3", v2, "")
		var switchedAt time.Time
		v2Release, switchedAt = activeOf("step 3: the release of build "+id+" is ACTIVE", func(_, buildID string) bool { return buildID == id })
		Expect(v2Release).ToNot(Equal(v1Release), "step 3: v2 has a release of its own")
		judge("step 3", targets, watches, v1, v2, switchedAt, routeSwitchSettle)
		cellSettles("step 3", rollbackScale)

		must("", WaitFor(ctx, "step 3: "+domain.Domain+" becomes active", domainActiveTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			read, err := engine.GetDomain(ctx, domain.Domain)
			if err != nil {
				return false, err.Error()
			}
			if read.Status == "failed" {
				Fail("step 3: " + domain.Domain + " ended failed")
			}
			return read.Status == "active", "status " + read.Status
		}))
		serves("step 3", "https://"+domain.Domain, v2, domainServeTimeout)
	})

	It("step 4: a deploy whose pods never get Ready fails and v2 keeps serving alone", func() {
		Expect(v2Release).ToNot(BeEmpty(), "step 4 needs the release of step 3")
		targets := []string{appURL, "https://" + domain.Domain}
		watches := watch(targets...)
		started := time.Now()
		id := build("step 4", bad, badDeployHealthcheck)
		var got buildDeploy
		must("", WaitFor(ctx, "step 4: the deploy of build "+id+" fails", badDeployTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			got = buildDeploy{}
			if err := engine.json(ctx, http.MethodGet, "/api/v1/builds/"+url.PathEscape(id), nil, nil, &got); err != nil {
				return false, err.Error()
			}
			if got.DeployStatus == "succeeded" {
				Fail("step 4: the deploy succeeded although the app does not serve " + badDeployHealthcheck)
			}
			return got.DeployStatus == "failed", "deploy_status " + got.DeployStatus
		}))
		By("step 4: deploy_error " + truncate(got.DeployError, 300))
		status, err := engine.Status(ctx, cellOperatorRollbackProject, ProbeEnvironment)
		must("step 4: read the status", err)
		Expect(status.ActiveRelease).ToNot(BeNil(), "step 4: the environment has no active release")
		Expect(status.ActiveRelease.ID).To(Equal(v2Release), "step 4: the failed deploy took the place of v2")
		judge("step 4", targets, watches, v2, v2, started, 0)

		ready, err := ReadyAppPods(ctx, HostKubectl, operatorDeliveryCell, namespace, ProbeApp)
		must("step 4: count the Ready pods", err)
		Expect(ready).To(Equal(rollbackScale), "step 4: the Ready pods are v2's, at the saved scale")
		r, err := ReadCellRelease(ctx, HostKubectl, operatorDeliveryCell, namespace)
		must("step 4: read the EnvironmentRelease", err)
		Expect(r.Revision).To(BeNumerically(">", revision), "step 4: the failed deploy reached the cell as a revision of its own")
		revision = r.Revision
	})

	It("step 5: a rollback brings v1 back with no failed request and keeps the scale and the domain (#625)", func() {
		Expect(v2Release).ToNot(BeEmpty(), "step 5 needs the release of step 3")
		targets := []string{appURL, "https://" + domain.Domain}
		watches := watch(targets...)
		reactivated, err := engine.Rollback(ctx, cellOperatorRollbackProject, ProbeEnvironment)
		must("step 5: roll back", err)
		Expect(reactivated).To(Equal(v1Release), "step 5: the rollback goes past the deploy that never activated, to v1")
		_, switchedAt := activeOf("step 5: release "+v1Release+" is ACTIVE again", func(id, _ string) bool { return id == v1Release })
		judge("step 5", targets, watches, v2, v1, switchedAt, routeSwitchSettle)
		cellSettles("step 5", rollbackScale)

		read, err := engine.GetDomain(ctx, domain.Domain)
		must("step 5: read "+domain.Domain, err)
		Expect(read.Status).To(Equal("active"), "step 5: the domain stays active after the rollback")
		domains, err := engine.ListDomains(ctx)
		must("step 5: list the domains", err)
		Expect(slices.ContainsFunc(domains, func(d DomainRecord) bool { return d.Domain == domain.Domain })).To(BeTrue(),
			"step 5: the team still lists "+domain.Domain)
	})
})
