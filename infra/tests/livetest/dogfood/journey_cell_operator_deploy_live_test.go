// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Cell operator deploy: the first deploy of an app to a new environment of the cell that
// delivers by operator, through the outbox, the cell's agent and the cell operator, with no
// Git, no Gitea and no Argo CD on the way. It proves slice 0 of the delivery through the cell
// operator:
//
//	step 1  a new account's team, pinned to the operator's cell before it has a project,
//	        creates a project; its bootstrap gives it a production environment whose
//	        delivery record on the Tenant names a UUID and the cell, and the outbox
//	        registered it there
//	step 2  the `loopscale` package from npm deploys the probe app with the round's marker
//	        in its version.txt
//	step 3  the API: the release is ACTIVE; the outbox has revision 1 alone, one deploy
//	        operation that succeeded with that release, exactly one deploy.succeeded event
//	        under delivery/<environment>/<operation>/succeeded, and one apply command the cell
//	        acknowledged at revision 1 and the environment's placement epoch
//	step 4  the cell: the EnvironmentRelease is at revision 1, observed and Ready; the app's
//	        one Deployment is controlled by an OwnershipRoot of that release; the barrier
//	        record is open at the operator's current leader generation with the Deployment's
//	        writes admitted and none pending; the namespace has the registry token and no pod
//	        of the app was refused or failed to pull its image, as the status of its pods and
//	        ReplicaSets showed it from before the deploy
//	step 5  absences: no Argo CD Application of the team on any cluster, no Gitea repository
//	        of the team, and a build log that shows no git at work
//	step 6  the public URL answers 200 with the round's marker, and the app times out dialing
//	        OpenBao and core's cell gateway, at the Services the cell points at them and at
//	        every address behind them (#1757)
//	step 7  the CLI's own build request, sent again with its Idempotency-Key, answers the same
//	        build, and the outbox gets no new revision, operation or command
//	step 8  a second deploy, with a new marker and so a new image, makes a second release
//	        ACTIVE; the public URL answers with the new marker, the first revision's root is
//	        retired, and no IngressRoute on the preview entry point leads to a Service of the
//	        retired instance (#1967)
//	step 9  the team's deletion, asked for the customer's way (DELETE /api/v1/tenants/{id}),
//	        ends within cellOperatorTeamDeletionTimeout, and the cell keeps no namespace of
//	        the team: the cell operator's retirement proved the environment's namespace empty
//	        and removed it. A deletion that hangs, as one did when core deleted the namespace
//	        under the retirement (#2030), fails the round instead of piling up on the cell
//
// The outbox, the operations and the events are read as the platform's background role, in
// read-only transactions (OpenDeliveryReader): no API route serves them to a tenant.
//
// What it leaves: nothing. Step 9 deletes the team and follows the deletion to its end; the
// clean up asks for it only when the round stopped before step 9, and deletes the identity.
// It counts the live delivery environments of the cell
// before it creates one and fails above liveDeliveryEnvironmentsCeiling, so deletions that do
// not end are seen as an accumulation instead of filling the cell; it never deletes anything
// outside the protocol.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=cell-operator-deploy
package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// cellOperatorDeployProject is each account's one project.
	cellOperatorDeployProject = "operator-deploy"
	// cellOperatorDeployBudget bounds the journey: an npm install, one first build of the
	// probe app, the delivery, the reads and the dials. The CLI group, which installs the same
	// package and deploys twice, rolls back and deletes, took 815 s at most (its entry in
	// infra/validate/environments/staging-journey-durations.json); this is the group's entry
	// there until a round measures it.
	// Step 9 fits in it: the group took 421 s in the round of c2d2737a6 without it, and step 9
	// waits at most cellOperatorTeamDeletionTimeout.
	cellOperatorDeployBudget = 15 * time.Minute
	// cellOperatorTeamDeletionTimeout bounds step 9: staging's grace period of two minutes
	// (tenantDeletionGracePeriod in infra/helmfile/values/staging/loop-runtime-api.yaml.gotmpl),
	// then the deletion of the project and the retirement of its environment on the cell. Not
	// measured yet: until #2030 no such deletion ended. Step 9 logs how long it took; replace
	// this with the longest of the first rounds and a margin.
	cellOperatorTeamDeletionTimeout = 7 * time.Minute

	// liveDeliveryEnvironmentsCeiling is how many live delivery environments the operator's
	// cell may hold when the journey starts. Each round asks for its team's deletion, so a
	// round's environment lives until the grace period runs out. The ceiling still holds if no
	// deletion ended for a whole day: the most validation rounds of one day between 2026-12-16
	// and 2026-12-27 was 28 (the dated *.validate.log files of the staging host). Above it,
	// deletions are not ending, something else creates environments, or the rebuild did not
	// clear them.
	liveDeliveryEnvironmentsCeiling = 30

	// deliveredTimeout is how long the outbox is given to show the acknowledged command and
	// the decided operation after the API reports the release ACTIVE; deliveredCellTimeout the
	// cell, to report the revision observed and Ready.
	deliveredTimeout     = 2 * time.Minute
	deliveredCellTimeout = 3 * time.Minute
	// replayWindow is how long the outbox is watched after the repeated request: one
	// observation timeout of the delivery (the Retry-After of ENVIRONMENT_RECOVERING) and a
	// pass of the build reconcile, which asks for the same operation again.
	replayWindow = 60 * time.Second
)

var _ = Describe("Cell operator deploy", Ordered, Label("live", "dogfood", "cell-operator-deploy"), func() {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		env        Env
		engine     *Engine
		reader     *DeliveryReader
		proxy      *RecordingProxy
		cli        CLIRunner
		core       string
		cell       string
		identityID string
		tenantID   string
		marker     string
		// Whether step 9 asked for the team's deletion.
		teamDeletionAsked bool
		// What steps 8 and 9 deploy and roll back.
		secondMarker    string
		secondReleaseID string
		// The OwnershipRoot of the Deployment step 4 found: the first revision's instance.
		firstRoot string
		// What step 1 created and step 2 deployed.
		environmentUID string
		buildID        string
		releaseID      string
		appURL         string
		namespace      string
		submission     RecordedRequest
		delivered      DeliveryState
		refusals       *AppRefusalWatch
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
		ctx, cancel = context.WithTimeout(context.Background(), cellOperatorDeployBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health before the journey")
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
		core = os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the admin secret, the Tenant, Gitea and the database address are read on core", CoreContextEnv)
		apiBase := strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)
		Expect(ClusterContexts()).To(ContainElement(core), "set %s to every cluster: step 5 looks for Argo CD Applications on each", ClusterContextsEnv)
		// One cell per round: the ceiling is counted on it, and a second operator cell gets a
		// group of its own rather than a longer round.
		operatorCells := strings.Fields(os.Getenv(CellIdentityCellsEnv))
		Expect(operatorCells).To(HaveLen(1), "%s must name the one cell that delivers by operator", CellIdentityCellsEnv)
		cell = operatorCells[0]
		Expect(ClusterContexts()).To(ContainElement(cell), "%s must name %s", ClusterContextsEnv, cell)
		marker = fmt.Sprintf("operator-deploy-%x", time.Now().UnixNano())

		var err error
		reader, err = OpenDeliveryReader(ctx, HostKubectl, core)
		must("set up: open the outbox read", err)
		live, err := reader.LiveDeliveryEnvironments(ctx, cell)
		must("set up: count the live delivery environments", err)
		Expect(live).To(BeNumerically("<", liveDeliveryEnvironmentsCeiling),
			"set up: %s holds %d live delivery environments, the ceiling is %d: each round asks for its team's deletion, so deletions are not ending, something else creates environments or the rebuild did not run",
			cell, live, liveDeliveryEnvironmentsCeiling)
		By(fmt.Sprintf("%s holds %d live delivery environments (ceiling %d)", cell, live, liveDeliveryEnvironmentsCeiling))

		email := SinkAddress("operator-deploy", time.Now())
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

		// The team goes to the operator's cell before it has a project, so its environment is
		// born there: a pin of a team with a live environment is refused.
		tenantID = claimTenant(tokenClaims(token))
		Expect(tenantID).ToNot(BeEmpty(), "set up: the new account's token names no team")
		operator, err := AdminServiceSecret(ctx, HostKubectl, core)
		must("set up: read the admin secret", err)
		pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, cell)
		must("set up: pin the team", err)
		Expect(pinned.NewCell).To(Equal(cell), "set up: the pin of team %s", tenantID)

		dir, err := os.MkdirTemp("", "cell-operator-deploy-")
		must("set up: the CLI's directory", err)
		DeferCleanup(func() { _ = os.RemoveAll(dir) })
		must("set up: prepare the CLI's directory", PrepareCLIDir(dir))
		must("set up: write the project", WriteCLIProject(dir, cellOperatorDeployProject, ""))
		must("set up: write the marker", WriteCLIProjectVersion(dir, marker))
		cloud := strings.TrimRight(env.CloudBaseURL, "/")
		proxy, err = StartRecordingProxy(cloud+"/engine", IsBuildSubmission)
		must("set up: start the recording proxy", err)
		cli = CLIRunner{Dir: dir, Image: CLINodeImage, APIURL: proxy.URL, CloudURL: cloud, Token: token}
		By(fmt.Sprintf("team %s on %s, marker %s", tenantID, cell, marker))
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent.
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Minute)
		defer stop()
		var failures []error
		if proxy != nil {
			if err := proxy.Close(cleanup); err != nil {
				failures = append(failures, fmt.Errorf("stop the recording proxy: %w", err))
			}
		}
		if reader != nil {
			if err := reader.Close(cleanup); err != nil {
				failures = append(failures, fmt.Errorf("close the outbox read: %w", err))
			}
		}
		// The team goes the customer's way, before its owner. Step 9 asked for it and followed
		// it to its end; a round that stopped before step 9 asks for it here.
		if engine != nil && tenantID != "" && !teamDeletionAsked {
			if _, err := engine.RequestTenantDeletion(cleanup, tenantID); err != nil {
				failures = append(failures, fmt.Errorf("ask for the deletion of team %s: %w", tenantID, err))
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
		Expect(ReportCleanupFailures(os.Stderr, "cell-operator-deploy", failures)).ToNot(HaveOccurred(), "clean up")
	})

	It("step 1: creates a project whose production environment the API registers for delivery on the operator's cell", func() {
		placed, err := TenantCell(ctx, HostKubectl, core, tenantID)
		must("step 1: read the Tenant", err)
		Expect(placed).To(Equal(cell), "step 1: the Tenant %s names its cell", tenantID)
		team, err := engine.CreateProject(ctx, cellOperatorDeployProject)
		must("step 1: create the project", err)
		Expect(team).To(Equal(tenantID), "step 1: the project belongs to the pinned team")

		// The project's bootstrap creates its production environment, as it does for every
		// customer: the API refuses to create one (domain.ReservedEnvironmentName).
		created, err := TenantDeliveryEnvironmentOf(ctx, HostKubectl, core, tenantID, cellOperatorDeployProject, ProbeEnvironment)
		must("step 1: read the delivery record of the project's "+ProbeEnvironment, err)
		Expect(created.CellID).To(Equal(cell), "step 1: the API places the environment on the team's cell")
		environmentUID = created.UID

		state, err := reader.State(ctx, environmentUID)
		must("step 1: read the outbox", err)
		Expect(state.Environment).ToNot(BeNil(), "step 1: the outbox has no delivery environment %s", environmentUID)
		e := state.Environment
		Expect([]string{e.TenantID, e.ProjectID, e.Environment, e.CellID}).To(Equal([]string{tenantID, cellOperatorDeployProject, ProbeEnvironment, cell}),
			"step 1: the delivery environment %s", environmentUID)
		Expect(e.Deleted).To(BeFalse(), "step 1: the delivery environment is live")
		Expect(e.LastRevision).To(BeZero(), "step 1: no revision before the first deploy")
		live, err := reader.LiveDeliveryEnvironments(ctx, cell)
		must("step 1: count the live delivery environments", err)
		Expect(live).To(BeNumerically("<=", liveDeliveryEnvironmentsCeiling), "step 1: %s holds %d live delivery environments", cell, live)
		By(fmt.Sprintf("step 1: environment %s on %s", environmentUID, cell))
	})

	It("step 2: deploys the probe app with the loopscale package from npm", func() {
		Expect(environmentUID).ToNot(BeEmpty(), "step 2 needs the environment of step 1")
		// Step 4 checks that no pod of the first deploy was refused or failed to pull. The
		// watch starts before the deploy, so it reads every version of the pods and
		// ReplicaSets the deploy creates.
		refusals = WatchAppRefusals(ctx, HostKubectl, HostKubectlStream, cell, ProbeApp)
		installCtx, cancelInstall := context.WithTimeout(ctx, cliInstallTimeout)
		defer cancelInstall()
		installed, err := cli.Run(installCtx, false, "npm", "install", "--no-audit", "--no-fund", "--loglevel=error", "loopscale@"+PublishedCLIVersion)
		must("step 2: npm install loopscale@"+PublishedCLIVersion, err)
		Expect(installed.ExitCode).To(Equal(0), "step 2: npm install loopscale@%s: %s", PublishedCLIVersion, truncate(installed.Stderr, 600))

		deployCtx, cancelDeploy := context.WithTimeout(ctx, cliDeployTimeout)
		defer cancelDeploy()
		var deployed struct {
			Status string `json:"status"`
			Apps   []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
				URL    string `json:"url"`
			} `json:"apps"`
		}
		result, err := cli.LoopscaleJSON(deployCtx, &deployed, "deploy", "--env", ProbeEnvironment, "--json")
		must("step 2: loopscale deploy", err)
		Expect(deployed.Status).To(Equal("success"), "step 2: the deploy succeeds\n%s", result.Report())
		Expect(deployed.Apps).To(HaveLen(1), "step 2: the deploy reports the one app\n%s", result.Report())
		Expect(deployed.Apps[0].Name).To(Equal(ProbeApp))

		var submissions []RecordedRequest
		for _, r := range proxy.Recorded() {
			if r.Status >= 200 && r.Status < 300 {
				submissions = append(submissions, r)
			}
		}
		Expect(submissions).To(HaveLen(1), "step 2: the CLI submitted one build: %d answered submissions", len(submissions))
		submission = submissions[0]
		Expect(submission.IdempotencyKey).ToNot(BeEmpty(), "step 2: the CLI sends its build with an Idempotency-Key")
		buildID, err = SubmittedBuildID(submission.Answer)
		must("step 2: the build of the deploy", err)
		By("step 2: build " + buildID)
	})

	It("step 3: the API activates the release through the outbox, once", func() {
		Expect(buildID).ToNot(BeEmpty(), "step 3 needs the build of step 2")
		must("", WaitFor(ctx, "step 3: the release of build "+buildID+" is ACTIVE", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, cellOperatorDeployProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			r := status.ActiveRelease
			if r == nil || r.BuildID != buildID || !strings.EqualFold(r.Status, "ACTIVE") || status.URL == "" {
				return false, fmt.Sprintf("active release %+v, sync %s", r, status.SyncStatus)
			}
			releaseID, appURL = r.ID, status.URL
			return true, ""
		}))
		must("", WaitFor(ctx, "step 3: the outbox shows revision 1 delivered and decided", deliveredTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			state, err := reader.State(ctx, environmentUID)
			if err != nil {
				return false, err.Error()
			}
			if err := DeliveredFirstRevision(state, cell, releaseID); err != nil {
				return false, err.Error()
			}
			delivered = state
			return true, ""
		}))
		By(fmt.Sprintf("step 3: release %s, operation %s, command %s", releaseID, delivered.Operations[0].ID, delivered.Commands[0].ID))
	})

	It("step 4: the cell runs the revision under the operator's root and the barrier", func() {
		Expect(releaseID).ToNot(BeEmpty(), "step 4 needs the release of step 3")
		var err error
		namespace, err = DeliveryNamespaceOf(ctx, HostKubectl, cell, environmentUID)
		must("step 4: the delivery namespace", err)

		var release OperatorRelease
		must("", WaitFor(ctx, "step 4: the EnvironmentRelease in "+namespace+" on "+cell+" is at revision 1, observed and Ready", deliveredCellTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			r, err := ReadOperatorRelease(ctx, HostKubectl, cell, namespace)
			if err != nil {
				return false, err.Error()
			}
			if err := r.AtFirstRevision(environmentUID); err != nil {
				return false, err.Error()
			}
			release = r
			return true, ""
		}))

		out, err := HostKubectl(ctx, "--context", cell, "-n", namespace, "get", "deployments", "-l", appNameLabel+"="+ProbeApp, "-o", "json")
		must("step 4: list the app's Deployments", err)
		deployments, err := ParseAppDeployments(out)
		must("step 4: read the app's Deployments", err)
		Expect(deployments).To(HaveLen(1), "step 4: one Deployment runs %s in %s", ProbeApp, namespace)
		deployment := deployments[0]
		Expect(deployment.ControllerKind).To(Equal("OwnershipRoot"), "step 4: the controller of the Deployment %s", deployment.Name)
		out, err = HostKubectl(ctx, "--context", cell, "-n", namespace, "get", "ownershiproots.runtime.getloopscale.com", deployment.ControllerName, "-o", "json")
		must("step 4: read the Deployment's root", err)
		root, err := ParseOwnershipRoot(out)
		must("step 4: the Deployment's root", err)
		must("step 4", deployment.ControlledByRootOf(root, release))
		firstRoot = deployment.ControllerName

		out, err = HostKubectl(ctx, "--context", cell, "-n", PlatformNamespace, "get", "configmap", leaderGenerationConfigMap, "-o", "json")
		must("step 4: read the leader generation", err)
		leader, err := ParseLeaderGeneration(out)
		must("step 4: the leader generation", err)
		out, err = HostKubectl(ctx, "--context", cell, "-n", PlatformNamespace, "get", "configmap", barrierRecordPrefix+environmentUID, "-o", "json")
		must("step 4: read the barrier record", err)
		record, err := ParseBarrierRecord(out)
		must("step 4: the barrier record", err)
		must("step 4", record.FencedByLeader(leader))

		// The signature policy reads the tenant's registry with the token the minter keeps in
		// the namespace: a first Deployment that came before it would have its pods refused
		// and backed off (the pull handoff of #1678).
		_, err = HostKubectl(ctx, "--context", cell, "-n", namespace, "get", "secret", tenantRegistryTokenSecret, "-o", "name")
		must("step 4: the registry token of "+namespace, err)
		Expect(refusals).ToNot(BeNil(), "step 4 needs the watch step 2 started")
		refused, err := refusals.Refusals(namespace)
		must("step 4: watch the pods and ReplicaSets of "+ProbeApp+" on "+cell+" from before the deploy", err)
		Expect(refused).To(BeEmpty(), "step 4: no pod of %s was refused or failed to pull its image", namespace)
		By(fmt.Sprintf("step 4: release %s at revision 1, root %s, leader generation %d", release.UID, deployment.ControllerName, leader))
	})

	It("step 5: neither Argo CD, nor Gitea, nor git took part", func() {
		Expect(buildID).ToNot(BeEmpty(), "step 5 needs the build of step 2")
		applications, err := ArgoApplicationsOfTenant(ctx, HostKubectl, ClusterContexts(), tenantID)
		must("step 5: list the Argo CD Applications", err)
		Expect(applications).To(BeEmpty(), "step 5: Argo CD has Applications of team %s", tenantID)

		repos, err := GiteaRepositoriesOfTenant(ctx, HostKubectl, core, tenantID)
		must("step 5: list the Gitea repositories", err)
		Expect(repos).To(BeEmpty(), "step 5: Gitea has repositories of team %s", tenantID)
		gitops, err := HostKubectl(ctx, "--context", core, "-n", platformNamespace, "get", "tenants.runtime.getloopscale.com", tenantID,
			"-o", "jsonpath={.status.gitopsRepo}")
		must("step 5: read the Tenant", err)
		Expect(strings.TrimSpace(gitops)).To(BeEmpty(), "step 5: the Tenant %s names a GitOps repository", tenantID)

		log, err := engine.BuildLogOf(ctx, buildID)
		must("step 5: read the build's log", err)
		gitLines, err := GitLinesOfBuildLog(log)
		must("step 5", err)
		Expect(gitLines).To(BeEmpty(), "step 5: the log of build %s shows git at work", buildID)
	})

	It("step 6: the public URL serves the round's marker, and the app cannot reach the platform", func() {
		Expect(appURL).To(HavePrefix("https://"), "step 6 needs the URL of step 3")
		must("", WaitFor(ctx, "step 6: GET "+appURL+"/version answers 200 with "+marker, cliServeTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			code, version, err := ProbeVersion(ctx, env.HTTPClient, appURL)
			if err != nil {
				return false, err.Error()
			}
			return code == http.StatusOK && version == marker, fmt.Sprintf("HTTP %d, version %q", code, version)
		}))

		targets, err := PlatformTargetsOfCell(ctx, HostKubectl, cell, true)
		must("step 6: what "+cell+" points at outside itself", err)
		for _, target := range targets {
			answer, err := ProbeDial(ctx, env.HTTPClient, appURL, target.Host, target.Port, false)
			must(fmt.Sprintf("step 6: ask the app to dial %s %s:%d", target.What, target.Host, target.Port), err)
			Expect(answer.TimedOut()).To(BeTrue(), "step 6: the tenant egress policy must drop %s %s:%d; the app saw: %s", target.What, target.Host, target.Port, answer)
		}
		By(fmt.Sprintf("step 6: %d platform addresses dropped", len(targets)))
	})

	It("step 7: the same request with the same operation gives the same revision and no new command", func() {
		Expect(delivered.Environment).ToNot(BeNil(), "step 7 needs the outbox of step 3")
		status, answer, err := engine.Repeat(ctx, submission)
		must("step 7: send the CLI's build request again", err)
		Expect(status).To(Equal(submission.Status), "step 7: the repeated request answers as the first did: %s", truncate(string(answer), 300))
		again, err := SubmittedBuildID(answer)
		must("step 7: the build of the repeated request", err)
		Expect(again).To(Equal(buildID), "step 7: the repeated request names the same build, so the same operation")

		Consistently(func() error {
			state, err := reader.State(ctx, environmentUID)
			if err != nil {
				return err
			}
			if err := ReplayChangedNothing(delivered, state); err != nil {
				return err
			}
			return DeliveredFirstRevision(state, cell, releaseID)
		}).WithContext(ctx).WithTimeout(replayWindow).WithPolling(pollInterval).Should(Succeed(),
			"step 7: the outbox of %s after the repeated request", environmentUID)
		Expect(slices.Equal(delivered.Revisions, []int64{1})).To(BeTrue(), "step 7: revision 1 alone")
	})

	It("step 8: a second deploy makes a second release active, served from its own instance", func() {
		Expect(releaseID).ToNot(BeEmpty(), "step 8 needs the release of step 3")
		Expect(firstRoot).ToNot(BeEmpty(), "step 8 needs the root of step 4")
		// The first instance's Services, read while it serves: once it is retired, no twin on
		// the preview entry point may still lead to one of them.
		out, err := HostKubectl(ctx, "--context", cell, "-n", namespace, "get", "services", "-o", "json")
		must("step 8: list the Services of "+namespace, err)
		retiring, err := ServicesControlledBy(out, firstRoot)
		must("step 8: the Services of root "+firstRoot, err)
		Expect(retiring).ToNot(BeEmpty(), "step 8: root %s controls no Service, so the app's route leads to none of its own", firstRoot)

		secondMarker = marker + "-2"
		must("step 8: write the second marker", WriteCLIProjectVersion(cli.Dir, secondMarker))
		deployCtx, cancelDeploy := context.WithTimeout(ctx, cliDeployTimeout)
		defer cancelDeploy()
		var deployed struct {
			Status string `json:"status"`
		}
		result, err := cli.LoopscaleJSON(deployCtx, &deployed, "deploy", "--env", ProbeEnvironment, "--json")
		must("step 8: loopscale deploy", err)
		Expect(deployed.Status).To(Equal("success"), "step 8: the second deploy succeeds\n%s", result.Report())
		must("", WaitFor(ctx, "step 8: a release other than "+releaseID+" is ACTIVE", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, cellOperatorDeployProject, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			r := status.ActiveRelease
			if r == nil || r.ID == releaseID || !strings.EqualFold(r.Status, "ACTIVE") {
				return false, fmt.Sprintf("active release %+v", r)
			}
			secondReleaseID = r.ID
			return true, ""
		}))
		must("", WaitFor(ctx, "step 8: GET "+appURL+"/version answers 200 with "+secondMarker, cliServeTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			code, version, err := ProbeVersion(ctx, env.HTTPClient, appURL)
			if err != nil {
				return false, err.Error()
			}
			return code == http.StatusOK && version == secondMarker, fmt.Sprintf("HTTP %d, version %q", code, version)
		}))
		must("", WaitFor(ctx, "step 8: root "+firstRoot+" of the first revision is retired", deliveredCellTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			out, err := HostKubectl(ctx, "--context", cell, "-n", namespace, "get", "ownershiproots.runtime.getloopscale.com", firstRoot, "--ignore-not-found", "-o", "name")
			if err != nil {
				return false, err.Error()
			}
			return strings.TrimSpace(out) == "", "the root is still there"
		}))
		out, err = HostKubectl(ctx, "--context", cell, "-n", namespace, "get", "ingressroutes.traefik.io", "-o", "json")
		must("step 8: list the IngressRoutes of "+namespace, err)
		stale, err := PreviewRoutesTo(out, retiring)
		must("step 8: the IngressRoutes of "+namespace, err)
		Expect(stale).To(BeEmpty(), "step 8: twins on the preview entry point lead to the retired instance's Services %v", retiring)
		By("step 8: release " + secondReleaseID)
	})

	It("step 9: the team's deletion ends and the cell keeps no namespace of the team", func() {
		Expect(namespace).ToNot(BeEmpty(), "step 9 needs the namespace of step 1")
		request, err := engine.RequestTenantDeletion(ctx, tenantID)
		must("step 9: ask for the deletion of team "+tenantID, err)
		teamDeletionAsked = true
		asked := time.Now()
		By("step 9: the team's grace period ends at " + request.GraceUntil)
		must("", WaitFor(ctx, "step 9: the deletion of team "+tenantID+" ends", cellOperatorTeamDeletionTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.TenantDeletionStatus(ctx, tenantID)
			if err != nil {
				return false, err.Error()
			}
			if status != "deleted" {
				return false, "status " + status
			}
			left, err := EnvironmentNamespaces(ctx, HostKubectl, cell, TenantLabelKey+"="+tenantID)
			if err != nil {
				return false, err.Error()
			}
			return len(left) == 0, fmt.Sprintf("deleted, and namespaces %v of the team are still on %s", left, cell)
		}))
		By(fmt.Sprintf("step 9: team %s deleted and its namespaces gone from %s %s after the request", tenantID, cell, time.Since(asked).Round(time.Second)))
	})

})
