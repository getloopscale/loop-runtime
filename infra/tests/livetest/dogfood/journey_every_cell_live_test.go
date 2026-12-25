// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Every cell: each cell of the platform deploys an app (#1002). On preprod Argo CD left
// cell-1 unreconciled for hours and no journey noticed, because the placement engine put
// every validation tenant on cell-0.
//
// The cells are the ones the ClusterCredentials on core name, and every cell context of the
// run must be among them. For each cell, at the same time, the journey signs up a new
// account and pins the account's team to the cell through the admin route
// (POST /api/v1/admin/tenants/pin, with the operator secret of the Secret
// loop-runtime-api-admin on core) before the team has a project: the Tenant resource is
// created at signup, so the pin moves it, and the journey checks it names the cell. It then
// creates a project, checks the Tenant resource still names the cell, deploys the probe app,
// and waits for its release to be ACTIVE and the app to answer /health. It then checks the
// app's Rollout is on that cell and on no other. On a cell that delivers by operator, the app
// must then time out dialing OpenBao and core's cell gateway, at the Services the cell points
// at them and at the nodes behind (#1094). A cell that cannot do any of this fails the
// journey with its own reason; the others still run to the end.
//
// At the end of each cell, whatever happened, the journey deletes the project, asks for the
// team's deletion and deletes the account's identity.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=every-cell
package dogfood

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// everyCellProject is each account's one project.
	everyCellProject = "every-cell"
	// everyCellBudget bounds the journey inside the 30 minutes of its group: the cells deploy
	// at the same time, each a first build and a first release.
	everyCellBudget = 25 * time.Minute
)

var _ = Describe("Every cell deploys", Label("live", "dogfood", "every-cell"), Ordered, func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      Env
		core     string
		apiBase  string
		operator string
		cells    []PlatformCell
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), everyCellBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the accounts it creates", KratosAdminEnv)
		core = os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the cells, the admin secret and the tenants are read on core", CoreContextEnv)
		apiBase = strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)

		var err error
		cells, err = PlatformCells(ctx, HostKubectl, core)
		Expect(err).ToNot(HaveOccurred())
		Expect(CellsWithoutCredential(cells, CellContexts())).To(BeEmpty(),
			"cell contexts of the run that no ClusterCredential names; the API cannot place a tenant there")
		cells, err = GitOpsCells(cells)
		Expect(err).ToNot(HaveOccurred())
		operator, err = AdminServiceSecret(ctx, HostKubectl, core)
		Expect(err).ToNot(HaveOccurred())
		ids := make([]string, 0, len(cells))
		for _, cell := range cells {
			ids = append(ids, cell.ID)
		}
		By("cells to deploy on: " + strings.Join(ids, ", "))
	})

	AfterAll(func() {
		if cancel != nil {
			cancel()
		}
	})

	It("deploys an app on a tenant pinned to each cell", func() {
		contexts := make([]string, 0, len(cells))
		for _, cell := range cells {
			contexts = append(contexts, cell.ID)
		}
		results := map[string]error{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, cell := range cells {
			wg.Add(1)
			go func(cell PlatformCell) {
				defer GinkgoRecover()
				defer wg.Done()
				err := deployOnCell(ctx, env, core, apiBase, operator, cell, contexts)
				mu.Lock()
				results[cell.ID] = err
				mu.Unlock()
			}(cell)
		}
		wg.Wait()
		Expect(JoinCellFailures(results)).To(Succeed(), "every cell must deploy an app")
	})
})

// deployOnCell runs the journey on one cell and returns why it failed, or nil. It removes what
// it created whatever happens; a removal that fails fails the cell too.
func deployOnCell(ctx context.Context, env Env, core, apiBase, operator string, cell PlatformCell, contexts []string) (err error) {
	logf := func(format string, args ...any) {
		GinkgoWriter.Printf("%s: "+format+"\n", append([]any{cell.ID}, args...)...)
	}
	if !cell.Connected {
		logf("a ClusterCredential reports the cell disconnected; deploying anyway, to see what a tenant gets")
	}

	email := SinkAddress("every-"+cell.ID, time.Now())
	password, err := NewPassword()
	if err != nil {
		return err
	}
	browser, answer, err := SignUp(ctx, env, email, password)
	if err != nil {
		return fmt.Errorf("sign up: %w", err)
	}
	if answer.Status != http.StatusOK {
		return fmt.Errorf("sign up: registration answered HTTP %d: %s", answer.Status, truncate(string(answer.Body), 300))
	}
	identityID, err := browser.IdentityID(ctx, env)
	if err != nil {
		return fmt.Errorf("read the new identity: %w", err)
	}
	var engine *Engine
	var tenantID string
	created := false
	defer func() {
		// A context of its own: the journey's may be spent, and a failed cell still removes
		// what it created.
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Minute)
		defer stop()
		var failures []error
		if created {
			if e := engine.DeleteProject(cleanup, everyCellProject); e != nil {
				failures = append(failures, fmt.Errorf("delete the project %s: %w", everyCellProject, e))
			}
		}
		if tenantID != "" {
			if e := engine.DeleteTenant(cleanup, tenantID); e != nil {
				failures = append(failures, fmt.Errorf("ask for the deletion of team %s: %w", tenantID, e))
			}
		}
		if e := DeleteIdentity(cleanup, env.HTTPClient, KratosAdminURL(), identityID); e != nil {
			failures = append(failures, fmt.Errorf("delete the identity %s: %w", identityID, e))
		}
		if len(failures) > 0 {
			err = errors.Join(append([]error{err}, failures...)...)
		}
	}()

	exchanged, err := browser.ExchangeSession(ctx, env)
	if err != nil {
		return fmt.Errorf("exchange the session: %w", err)
	}
	token, _ := exchanged.JSON()["access_token"].(string)
	if exchanged.Status != http.StatusOK || token == "" {
		return fmt.Errorf("the session of the new account was not exchanged for a token (HTTP %d)", exchanged.Status)
	}
	engine = NewEngine(env, token)
	tenantID, err = TokenTenant(token)
	if err != nil {
		return fmt.Errorf("read the team of the new account: %w", err)
	}

	// The pin comes before the first project, so the team is placed before anything is
	// deployed for it.
	pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, cell.ID)
	if err != nil {
		return err
	}
	if pinned.NewCell != cell.ID {
		return fmt.Errorf("the pin of team %s answered new_cell %q", tenantID, pinned.NewCell)
	}
	logf("team %s pinned before its first project (was on %q)", tenantID, pinned.PreviousCell)
	if placed, err := TenantCell(ctx, HostKubectl, core, tenantID); err != nil {
		return err
	} else if placed != cell.ID {
		return fmt.Errorf("the Tenant %s names cell %q after the pin", tenantID, placed)
	}

	team, err := engine.CreateProject(ctx, everyCellProject)
	if err != nil {
		return fmt.Errorf("create the project %s: %w", everyCellProject, err)
	}
	created = true
	if team != tenantID {
		return fmt.Errorf("the project %s was created in team %s, not in the pinned team %s", everyCellProject, team, tenantID)
	}
	// The project create ensures the Tenant resource again, and must leave its cell alone.
	if placed, err := TenantCell(ctx, HostKubectl, core, tenantID); err != nil {
		return err
	} else if placed != cell.ID {
		return fmt.Errorf("the Tenant %s names cell %q after the project create, want %s, the cell of the pin", tenantID, placed, cell.ID)
	}

	manifest, err := ProbeAppManifest(everyCellProject)
	if err != nil {
		return err
	}
	bundle, err := ProbeAppBundle(everyCellProject)
	if err != nil {
		return err
	}
	sourceID, err := engine.UploadSource(ctx, manifest, bundle)
	if err != nil {
		return fmt.Errorf("upload the source: %w", err)
	}
	buildID, err := engine.SubmitBuild(ctx, map[string]any{
		"project_id": everyCellProject, "environment": ProbeEnvironment, "commit_sha": sourceID,
		"apps": []map[string]any{{
			"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
		}},
	})
	if err != nil {
		return fmt.Errorf("submit the build: %w", err)
	}
	logf("build %s submitted", buildID)

	var ended Build
	if err := WaitFor(ctx, cell.ID+": build "+buildID+" ends", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
		build, err := engine.GetBuild(ctx, buildID)
		if err != nil {
			return false, err.Error()
		}
		ended = build
		outcome := BuildOutcome(build.Status)
		return outcome != "running", "build status " + build.Status
	}); err != nil {
		return err
	}
	if BuildOutcome(ended.Status) != "succeeded" {
		return fmt.Errorf("build %s ended %s: %s", buildID, ended.Status, ended.Error)
	}

	var appURL string
	if err := WaitFor(ctx, cell.ID+": the release of build "+buildID+" is ACTIVE and serves /health", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
		status, err := engine.Status(ctx, everyCellProject, ProbeEnvironment)
		if err != nil {
			return false, err.Error()
		}
		release := status.ActiveRelease
		if release == nil || release.BuildID != buildID || !strings.EqualFold(release.Status, "ACTIVE") || status.URL == "" {
			return false, fmt.Sprintf("active release %+v, sync %s", release, status.SyncStatus)
		}
		code, err := CallApp(ctx, env.HTTPClient, status.URL, "/health")
		if err != nil {
			return false, err.Error()
		}
		appURL = status.URL
		return code == http.StatusOK, fmt.Sprintf("GET %s/health: HTTP %d", status.URL, code)
	}); err != nil {
		return err
	}

	namespace := TenantNamespace(tenantID, everyCellProject, ProbeEnvironment)
	rollout := everyCellProject + "-" + ProbeApp
	holding, err := CellsRunningRollout(ctx, HostKubectl, contexts, namespace, rollout)
	if err != nil {
		return err
	}
	if !slices.Equal(holding, []string{cell.ID}) {
		return fmt.Errorf("the Rollout %s/%s is on %v, want on %s alone", namespace, rollout, holding, cell.ID)
	}
	logf("the app of team %s serves from %s", tenantID, cell.ID)

	// A cell that delivers by operator points at OpenBao and at core's cell gateway: its
	// tenants' egress policy must drop both, at the Services and at the nodes behind them.
	targets, err := PlatformTargetsOfCell(ctx, HostKubectl, cell.ID, slices.Contains(strings.Fields(os.Getenv(CellIdentityCellsEnv)), cell.ID))
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		logf("points at neither OpenBao nor the cell gateway")
	}
	for _, target := range targets {
		answer, err := ProbeDial(ctx, env.HTTPClient, appURL, target.Host, target.Port, false)
		if err != nil {
			return fmt.Errorf("ask the app to dial %s %s:%d: %w", target.What, target.Host, target.Port, err)
		}
		if !answer.TimedOut() {
			return fmt.Errorf("the tenant egress policy must drop %s %s:%d; the app saw: %s", target.What, target.Host, target.Port, answer)
		}
		logf("the app cannot reach %s %s:%d", target.What, target.Host, target.Port)
	}
	return nil
}
