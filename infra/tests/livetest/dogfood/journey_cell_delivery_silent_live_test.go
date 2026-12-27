// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// A cell whose delivery agent stops is paged (#1395). The journey stops the delivery agent
// of cell-1, deploys an app to a team pinned to cell-1, and waits for
// LoopRuntimeCellDeliveryStalled to fire for cell-1 and for no other cell. It then starts the
// agent again and waits for the alert to resolve and the release to become ACTIVE: the
// command the stopped agent left waits in the outbox and is delivered once an agent claims.
//
// The alert keeps its production threshold: a command due for 3 minutes, for 5 minutes, so
// the journey takes about 12 minutes past the build and runs in a group of its own.
//
// It runs only where the cell runs its agent and the API's cell gateway answers it; anywhere
// else it fails with the reason (DeliveryJourneyRefusal). It is not in JOURNEYS while
// cellDelivery.agent.enabled is false in the staging values, and the change that enables
// the agent lists it.
//
// Build with: go test -tags=live -timeout 30m ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=cell-delivery-silent
package dogfood

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

const (
	// silentCell is the cell whose agent the journey stops: cell-0 carries the other
	// journeys' deploys, which this one must not hold up.
	silentCell    = "cell-1"
	silentProject = "delivery-silent"
	silentAlert   = "LoopRuntimeCellDeliveryStalled"
	// silentBudget bounds the journey: a first build, 3 minutes until the command is
	// overdue, 5 minutes of the alert's for, a minute each of scrape, collector and rule
	// evaluation, and the delivery once the agent is back. With the restore of the agent
	// (restoreBound) and the three deletions (cleanupStep each) after it, the journey ends
	// within 28 minutes, inside the 30 validate.sh gives each journey (-test.timeout), so
	// the restore and the deletions always run.
	silentBudget = 22 * time.Minute
	restoreBound = 3 * time.Minute
	cleanupStep  = time.Minute
	// alertTimeout is how long after the release is due the alert has to fire.
	alertTimeout = 13 * time.Minute
)

var _ = Describe("A cell whose delivery agent stops is paged", Label("live", "dogfood", "cell-delivery-silent"), Ordered, func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      Env
		core     string
		apiBase  string
		operator string
		query    alertsignals.Query
		replicas int
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), silentBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
		core = os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the admin secret and the tenant are read on core", CoreContextEnv)
		apiBase = strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)
		store := os.Getenv(metricsStoreEnv)
		Expect(store).ToNot(BeEmpty(), "set %s: the journey reads the alert from the metrics store", metricsStoreEnv)
		Expect(CellContexts()).To(ContainElement(silentCell), "the run has no kubectl context for %s", silentCell)
		query = alertsignals.PrometheusQuery(&http.Client{Timeout: 30 * time.Second}, store)

		var installed bool
		var err error
		replicas, installed, err = DeliveryAgentReplicas(ctx, HostKubectl, silentCell)
		Expect(err).ToNot(HaveOccurred())
		claimed, err := query(ctx, fmt.Sprintf(`loop_runtime_delivery_last_claim_age_seconds{cell=%q} < 60`, silentCell))
		Expect(err).ToNot(HaveOccurred())
		refusal := DeliveryJourneyRefusal(silentCell, installed, replicas, claimed > 0)
		Expect(refusal).To(BeEmpty(), "the journey cannot run here")
		firing, err := query(ctx, fmt.Sprintf(`ALERTS{alertname=%q,alertstate="firing"}`, silentAlert))
		Expect(err).ToNot(HaveOccurred())
		Expect(firing).To(BeZero(), "%s already fires before the journey stops an agent", silentAlert)
		operator, err = AdminServiceSecret(ctx, HostKubectl, core)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterAll(func() {
		if cancel != nil {
			cancel()
		}
	})

	It("fires for the cell alone, and resolves once the agent claims again", func() {
		tenant, err := newPinnedTenant(ctx, env, apiBase, operator, silentCell, silentProject)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { Expect(tenant.Close()).To(Succeed()) })

		// Registered before the agent stops, so a scale that is applied and then fails to
		// settle still brings the agent back.
		restored := false
		DeferCleanup(func() {
			if restored {
				return
			}
			// A context of its own: the journey's may be spent, and the agent must come back.
			restore, stop := context.WithTimeout(context.Background(), restoreBound)
			defer stop()
			Expect(scaleDeliveryAgent(restore, silentCell, replicas)).To(Succeed())
		})
		By(fmt.Sprintf("stopping the delivery agent of %s (%d replicas)", silentCell, replicas))
		Expect(scaleDeliveryAgent(ctx, silentCell, 0)).To(Succeed())

		buildID, err := tenant.deployProbe(ctx)
		Expect(err).ToNot(HaveOccurred())
		By("build " + buildID + " succeeded; its release now waits in the outbox for " + silentCell)

		Expect(WaitFor(ctx, silentAlert+" fires for "+silentCell, alertTimeout, 20*time.Second, func(ctx context.Context) (bool, string) {
			n, err := query(ctx, fmt.Sprintf(`ALERTS{alertname=%q,alertstate="firing",cell=%q}`, silentAlert, silentCell))
			if err != nil {
				return false, err.Error()
			}
			return n > 0, "firing series: " + strconv.Itoa(n)
		})).To(Succeed())
		others, err := query(ctx, fmt.Sprintf(`ALERTS{alertname=%q,alertstate="firing",cell!=%q}`, silentAlert, silentCell))
		Expect(err).ToNot(HaveOccurred())
		Expect(others).To(BeZero(), "%s fires for a cell whose agent runs", silentAlert)
		// The alert must be about this deploy: with no agent, its release is not delivered.
		Expect(tenant.notActive(ctx, buildID)).To(Succeed())

		By(fmt.Sprintf("starting the delivery agent of %s again", silentCell))
		Expect(scaleDeliveryAgent(ctx, silentCell, replicas)).To(Succeed())
		restored = true
		Expect(WaitFor(ctx, silentAlert+" resolves for "+silentCell, 5*time.Minute, 20*time.Second, func(ctx context.Context) (bool, string) {
			n, err := query(ctx, fmt.Sprintf(`ALERTS{alertname=%q,cell=%q}`, silentAlert, silentCell))
			if err != nil {
				return false, err.Error()
			}
			return n == 0, "alert series: " + strconv.Itoa(n)
		})).To(Succeed())
		// Resolved because the agent claims again, not because the series went away.
		claimed, err := query(ctx, fmt.Sprintf(`loop_runtime_delivery_last_claim_age_seconds{cell=%q} < 60`, silentCell))
		Expect(err).ToNot(HaveOccurred())
		Expect(claimed).To(BeNumerically(">", 0), "%s resolved for %s with no recent claim of the cell", silentAlert, silentCell)
		Expect(tenant.awaitActive(ctx, buildID)).To(Succeed())
	})
})

// scaleDeliveryAgent sets the replicas of the cell's delivery agent and waits for them.
func scaleDeliveryAgent(ctx context.Context, cell string, replicas int) error {
	if _, err := HostKubectl(ctx, "--context", cell, "-n", platformNamespace, "scale", "deployment", DeliveryAgentDeployment,
		"--replicas", strconv.Itoa(replicas)); err != nil {
		return err
	}
	return WaitFor(ctx, fmt.Sprintf("%s on %s has %d pods", DeliveryAgentDeployment, cell, replicas), 3*time.Minute, 5*time.Second, func(ctx context.Context) (bool, string) {
		out, err := HostKubectl(ctx, "--context", cell, "-n", platformNamespace, "get", "deployment", DeliveryAgentDeployment,
			"-o", "jsonpath={.status.replicas}/{.status.readyReplicas}")
		if err != nil {
			return false, err.Error()
		}
		// An empty count is zero: the status leaves out what it does not have.
		total, ready, _ := strings.Cut(out, "/")
		if replicas == 0 {
			return total == "" || total == "0", "pods " + out
		}
		return total == strconv.Itoa(replicas) && ready == strconv.Itoa(replicas), "pods " + out
	})
}

// pinnedTenant is a new account whose team is pinned to one cell, with one project.
type pinnedTenant struct {
	env        Env
	engine     *Engine
	cell       string
	project    string
	tenantID   string
	identityID string
}

// newPinnedTenant signs up an account, creates its project and pins its team to the cell
// through the admin route. What it created before a failure is removed.
func newPinnedTenant(ctx context.Context, env Env, apiBase, operator, cell, project string) (_ *pinnedTenant, err error) {
	t := &pinnedTenant{env: env, cell: cell, project: project}
	defer func() {
		if err != nil {
			err = errors.Join(err, t.Close())
		}
	}()
	password, err := NewPassword()
	if err != nil {
		return nil, err
	}
	browser, answer, err := SignUp(ctx, env, SinkAddress(project+"-"+cell, time.Now()), password)
	if err != nil {
		return nil, fmt.Errorf("sign up: %w", err)
	}
	if answer.Status != http.StatusOK {
		return nil, fmt.Errorf("sign up: registration answered HTTP %d: %s", answer.Status, truncate(string(answer.Body), 300))
	}
	if t.identityID, err = browser.IdentityID(ctx, env); err != nil {
		return nil, fmt.Errorf("read the new identity: %w", err)
	}
	exchanged, err := browser.ExchangeSession(ctx, env)
	if err != nil {
		return nil, fmt.Errorf("exchange the session: %w", err)
	}
	token, _ := exchanged.JSON()["access_token"].(string)
	if exchanged.Status != http.StatusOK || token == "" {
		return nil, fmt.Errorf("the session of the new account was not exchanged for a token (HTTP %d)", exchanged.Status)
	}
	t.engine = NewEngine(env, token)
	if t.tenantID, err = t.engine.CreateProject(ctx, project); err != nil {
		return nil, fmt.Errorf("create the project %s: %w", project, err)
	}
	pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, t.tenantID, cell)
	if err != nil {
		return nil, err
	}
	if pinned.NewCell != cell {
		return nil, fmt.Errorf("the pin of team %s answered new_cell %q", t.tenantID, pinned.NewCell)
	}
	return t, nil
}

// deployProbe builds the probe app for the project's environment and returns the build
// once it succeeded; its release is left to the delivery.
func (t *pinnedTenant) deployProbe(ctx context.Context) (string, error) {
	manifest, err := ProbeAppManifest(t.project)
	if err != nil {
		return "", err
	}
	bundle, err := ProbeAppBundle(t.project)
	if err != nil {
		return "", err
	}
	sourceID, err := t.engine.UploadSource(ctx, manifest, bundle)
	if err != nil {
		return "", fmt.Errorf("upload the source: %w", err)
	}
	buildID, err := t.engine.SubmitBuild(ctx, map[string]any{
		"project_id": t.project, "environment": ProbeEnvironment, "commit_sha": sourceID,
		"apps": []map[string]any{{
			"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
		}},
	})
	if err != nil {
		return "", fmt.Errorf("submit the build: %w", err)
	}
	var ended Build
	if err := WaitFor(ctx, "build "+buildID+" ends", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
		build, err := t.engine.GetBuild(ctx, buildID)
		if err != nil {
			return false, err.Error()
		}
		ended = build
		return BuildOutcome(build.Status) != "running", "build status " + build.Status
	}); err != nil {
		return "", err
	}
	if BuildOutcome(ended.Status) != "succeeded" {
		return "", fmt.Errorf("build %s ended %s: %s", buildID, ended.Status, ended.Error)
	}
	return buildID, nil
}

// notActive fails when the build's release is ACTIVE.
func (t *pinnedTenant) notActive(ctx context.Context, buildID string) error {
	status, err := t.engine.Status(ctx, t.project, ProbeEnvironment)
	if err != nil {
		return err
	}
	if release := status.ActiveRelease; release != nil && release.BuildID == buildID && strings.EqualFold(release.Status, "ACTIVE") {
		return fmt.Errorf("the release of build %s is ACTIVE on %s with its delivery agent stopped: it was not delivered through the outbox", buildID, t.cell)
	}
	return nil
}

// awaitActive waits for the build's release to be ACTIVE on the cell and to serve /health.
func (t *pinnedTenant) awaitActive(ctx context.Context, buildID string) error {
	if err := WaitFor(ctx, "the release of build "+buildID+" is ACTIVE and serves /health", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
		status, err := t.engine.Status(ctx, t.project, ProbeEnvironment)
		if err != nil {
			return false, err.Error()
		}
		release := status.ActiveRelease
		if release == nil || release.BuildID != buildID || !strings.EqualFold(release.Status, "ACTIVE") || status.URL == "" {
			return false, fmt.Sprintf("active release %+v, sync %s", release, status.SyncStatus)
		}
		code, err := CallApp(ctx, t.env.HTTPClient, status.URL, "/health")
		if err != nil {
			return false, err.Error()
		}
		return code == http.StatusOK, fmt.Sprintf("GET %s/health: HTTP %d", status.URL, code)
	}); err != nil {
		return err
	}
	namespace := TenantNamespace(t.tenantID, t.project, ProbeEnvironment)
	holding, err := CellsRunningRollout(ctx, HostKubectl, CellContexts(), namespace, t.project+"-"+ProbeApp)
	if err != nil {
		return err
	}
	if !slices.Equal(holding, []string{t.cell}) {
		return fmt.Errorf("the Rollout of %s is on %v, want on %s alone", namespace, holding, t.cell)
	}
	return nil
}

// Close deletes the project, asks for the team's deletion and deletes the identity, each
// that was created, each under a context of its own of cleanupStep, so one deletion that
// takes its whole bound leaves the others theirs.
func (t *pinnedTenant) Close() error {
	step := func(do func(context.Context) error) error {
		ctx, stop := context.WithTimeout(context.Background(), cleanupStep)
		defer stop()
		return do(ctx)
	}
	var failures []error
	if t.tenantID != "" {
		if err := step(func(ctx context.Context) error { return t.engine.DeleteProject(ctx, t.project) }); err != nil {
			failures = append(failures, fmt.Errorf("delete the project %s: %w", t.project, err))
		}
		if err := step(func(ctx context.Context) error { return t.engine.DeleteTenant(ctx, t.tenantID) }); err != nil {
			failures = append(failures, fmt.Errorf("ask for the deletion of team %s: %w", t.tenantID, err))
		}
	}
	if t.identityID != "" {
		if err := step(func(ctx context.Context) error {
			return DeleteIdentity(ctx, t.env.HTTPClient, KratosAdminURL(), t.identityID)
		}); err != nil {
			failures = append(failures, fmt.Errorf("delete the identity %s: %w", t.identityID, err))
		}
	}
	return errors.Join(failures...)
}
