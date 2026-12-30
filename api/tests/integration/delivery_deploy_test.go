// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// The deploy of a completed build, against a real PostgreSQL, through the service the build
// orchestrator calls. An environment registered for delivery records the build's release and
// asks for its operation in one transaction; any other environment takes the GitOps path.

// gitOpsDelivery stands in for the GitOps path: it only counts the deploys sent to it.
type gitOpsDelivery struct {
	mu        sync.Mutex
	activated []string
}

func (g *gitOpsDelivery) Activate(_ context.Context, build deploycontracts.ActivationBuild, _ deploycontracts.BuildCallbackRequest) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.activated = append(g.activated, build.ID)
	return nil
}

func (g *gitOpsDelivery) Rollback(context.Context, deploycontracts.RollbackDeliveryRequest) error {
	return errors.New("gitOpsDelivery: no rollback in these tests")
}

func (g *gitOpsDelivery) AwaitRollback(context.Context, deploycontracts.RollbackDeliveryRequest) error {
	return errors.New("gitOpsDelivery: no rollback in these tests")
}

func (g *gitOpsDelivery) RefuseRollback(context.Context, string, string, string) error {
	return nil
}

func (g *gitOpsDelivery) RollbackConverged(context.Context, deploycontracts.RollbackDeliveryRequest) (bool, error) {
	return false, errors.New("gitOpsDelivery: no rollback in these tests")
}

func (g *gitOpsDelivery) builds() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.activated...)
}

type deployFixture struct {
	deliveryOutboxFixture
	deploy *release.OperatorDeploy
	router *release.DeliveryRouter
	gitOps *gitOpsDelivery
	// pool is the deploying pool, as the reconcile and the reapers of its binary use it.
	pool *db.PgxAdapter
}

// Both pools deploy in production: the API's orchestrator on the tenant scoped request pool
// (loop_runtime_api), the controller's on the background pool (loop_runtime_worker), whose
// role runs an outbox function only as the first write of its transaction.
var deployPools = []string{"request", "worker"}

// eachDeployPool runs test once on each pool that deploys.
func eachDeployPool(t *testing.T, test func(t *testing.T, f deployFixture)) {
	for _, pool := range deployPools {
		t.Run(pool, func(t *testing.T) { test(t, newDeployFixture(t, pool)) })
	}
}

func newDeployFixture(t *testing.T, pool string) deployFixture {
	t.Helper()
	f := newDeliveryOutboxFixture(t)
	adapter := f.request
	if pool == "worker" {
		adapter = &db.PgxAdapter{Pool: f.worker}
	}
	deploy := release.NewOperatorDeploy(release.OperatorDeployDeps{
		Reader:   adapter,
		Outbox:   &store.PostgresDeliveryOutbox{DB: adapter},
		Pool:     adapter.Pool,
		Releases: store.NewReleaseStoreSqlc(adapter),
	})
	gitOps := &gitOpsDelivery{}
	// Registered after the outbox fixture, so it runs first: releases refer to builds and
	// builds to projects, which the fixture's cleanup removes with the tenants.
	t.Cleanup(func() {
		ctx := context.Background()
		for _, q := range []string{
			`DELETE FROM releases WHERE tenant_id = $1`,
			`DELETE FROM builds WHERE tenant_id = $1`,
			`DELETE FROM projects WHERE tenant_id = $1`,
		} {
			if _, err := f.admin.Exec(ctx, q, doutTenant); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
	})
	return deployFixture{
		deliveryOutboxFixture: f,
		deploy:                deploy,
		router:                &release.DeliveryRouter{Operator: deploy, GitOps: gitOps},
		gitOps:                gitOps,
		pool:                  adapter,
	}
}

// completedBuild seeds a project of the environment, if it has none, and a build of it that
// completed, and returns the build and the result its reconcile hands to the delivery.
func (f deployFixture) completedBuild(t *testing.T, project, environment string) (deploycontracts.ActivationBuild, deploycontracts.BuildCallbackRequest) {
	t.Helper()
	ctx := context.Background()
	projectRef := "prj-" + project
	if _, err := f.admin.Exec(ctx, `INSERT INTO projects (id, tenant_id, name, created_by) VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO NOTHING`, projectRef, doutTenant, project, doutOwner); err != nil {
		t.Fatalf("seed project %s: %v", project, err)
	}
	build := deploycontracts.ActivationBuild{
		ID: "bld-" + uuid.NewString(), TenantID: doutTenant, ProjectID: project, Environment: environment,
		CreatedBy: doutOwner, CorrelationID: "corr-" + uuid.NewString(), CreatedAt: time.Now(),
	}
	if _, err := f.admin.Exec(ctx, `INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by, project_ref)
		VALUES ($1, $2, $3, $4, 'RELEASING', $5, $6, $7)`,
		build.ID, doutTenant, project, environment, build.CorrelationID, doutOwner, projectRef); err != nil {
		t.Fatalf("seed build: %v", err)
	}
	render := manifests.RenderInput{
		TenantID: doutTenant, ProjectID: project, Environment: environment, BuildID: build.ID,
		BaseDomain: "apps.example.com", ClusterIssuerName: "letsencrypt", Plan: "pro", AppRequestBodyLimit: 32 << 20,
		Apps: []manifests.AppManifestInput{{
			Name: "web", Type: manifests.ServiceTypeServer, Port: 8080,
			ImageRef: "registry.example/web@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		}},
	}
	text, err := manifests.Render(render)
	if err != nil {
		t.Fatalf("render the build: %v", err)
	}
	return build, deploycontracts.BuildCallbackRequest{
		Status: "succeeded", Manifests: text, Snapshot: manifests.SnapshotOf{Input: render},
		Apps: []deploycontracts.AppRelease{{Name: "web"}},
	}
}

// renderOf is the render input whose snapshot the build's result carries.
func renderOf(t *testing.T, result deploycontracts.BuildCallbackRequest) manifests.RenderInput {
	t.Helper()
	source, ok := result.Snapshot.(manifests.SnapshotOf)
	if !ok {
		t.Fatalf("the result's snapshot source is %T, want a render input", result.Snapshot)
	}
	return source.Input
}

// registered registers the build's environment for delivery, as the creation of an
// environment in a cell of the operator does.
func (f deployFixture) registered(t *testing.T, build deploycontracts.ActivationBuild) ports.DeliveryEnvironment {
	t.Helper()
	env, err := f.outbox.RegisterEnvironment(asTenant(doutTenant), doutTenant, build.ProjectID, build.Environment, "cell-1")
	if err != nil {
		t.Fatalf("register %s/%s: %v", build.ProjectID, build.Environment, err)
	}
	return env
}

func (f deployFixture) releasesOf(t *testing.T, buildID string) (ids []string, statuses []string) {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT id, status FROM releases WHERE build_id = $1 ORDER BY created_at`, buildID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			t.Fatal(err)
		}
		ids, statuses = append(ids, id), append(statuses, status)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids, statuses
}

// operationOf is what delivery_operations holds of the deploy's operation.
func (f deployFixture) operationOf(t *testing.T, env ports.DeliveryEnvironment, operationID string) (state, releaseID string, revision *int64) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT state, release_id, revision FROM delivery_operations
		WHERE environment_uid = $1 AND operation_id = $2`, env.UID, operationID).Scan(&state, &releaseID, &revision); err != nil {
		t.Fatalf("operation %s: %v", operationID, err)
	}
	return state, releaseID, revision
}

func (f deployFixture) revisionSnapshotDigest(t *testing.T, env ports.DeliveryEnvironment, revision int64) string {
	t.Helper()
	var digest string
	if err := f.admin.QueryRow(context.Background(), `SELECT snapshot_digest FROM delivery_revisions
		WHERE environment_uid = $1 AND revision = $2`, env.UID, revision).Scan(&digest); err != nil {
		t.Fatalf("revision %d: %v", revision, err)
	}
	return digest
}

func (f deployFixture) operationsOfTenant(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_operations WHERE tenant_id = $1`, doutTenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An environment that is not registered for delivery keeps the GitOps path: the router hands
// the build to it, and the outbox records nothing.
func TestDeployOfAnEnvironmentNotRegisteredForDeliveryTakesTheGitOpsPath(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "gitops")

		if err := f.router.Activate(asTenant(doutTenant), build, result); err != nil {
			t.Fatalf("activate: %v", err)
		}
		if got := f.gitOps.builds(); len(got) != 1 || got[0] != build.ID {
			t.Fatalf("builds sent to the GitOps path = %v, want [%s]", got, build.ID)
		}
		if registered, err := f.deploy.Registered(asTenant(doutTenant), doutTenant, build.ProjectID, build.Environment); err != nil || registered {
			t.Fatalf("registered = %v, %v; want false", registered, err)
		}
		if n := f.operationsOfTenant(t); n != 0 {
			t.Fatalf("delivery operations = %d, want none", n)
		}
		if ids, _ := f.releasesOf(t, build.ID); len(ids) != 0 {
			t.Fatalf("releases recorded by the router = %v, want none: the GitOps path records its own", ids)
		}
	})
}

// A registered environment gets the build's release, READY, and the deploy's operation at
// revision 1, whose snapshot is the render of the build; nothing goes to the GitOps path.
func TestDeployOfARegisteredEnvironmentRecordsTheReleaseAndRevisionOne(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "operator")
		env := f.registered(t, build)

		if err := f.router.Activate(asTenant(doutTenant), build, result); err != nil {
			t.Fatalf("activate: %v", err)
		}
		if got := f.gitOps.builds(); len(got) != 0 {
			t.Fatalf("builds sent to the GitOps path = %v, want none", got)
		}
		ids, statuses := f.releasesOf(t, build.ID)
		if len(ids) != 1 || statuses[0] != "READY" {
			t.Fatalf("releases of the build = %v %v, want one READY", ids, statuses)
		}
		opID := release.DeployOperationID(build.ID)
		if _, err := uuid.Parse(opID); err != nil {
			t.Fatalf("operation ID %q: %v", opID, err)
		}
		if again := release.DeployOperationID(build.ID); again != opID {
			t.Fatalf("operation ID of the same build = %s then %s", opID, again)
		}
		if other := release.DeployOperationID(build.ID + "x"); other == opID {
			t.Fatalf("two builds share the operation ID %s", opID)
		}
		state, releaseID, revision := f.operationOf(t, env, opID)
		if state != "in_flight" || releaseID != ids[0] || revision == nil || *revision != 1 {
			t.Fatalf("operation = %s, release %s, revision %v; want in_flight, %s, 1", state, releaseID, revision, ids[0])
		}
		snapshot, err := manifests.RenderSnapshot(renderOf(t, result))
		if err != nil {
			t.Fatalf("render the snapshot: %v", err)
		}
		if got, want := f.revisionSnapshotDigest(t, env, 1), store.SnapshotDigest(snapshot); got != want {
			t.Fatalf("snapshot digest of revision 1 = %s, want the render's %s", got, want)
		}
		if all, pending := f.commandsOf(t, env); all != 1 || pending != 1 {
			t.Fatalf("commands %d, pending %d, want one pending command", all, pending)
		}
	})
}

// A build rendered as every process renders it, with progressive delivery on (a process
// without it refuses to start, ErrDirectDeliveryRefused), reaches an operator cell's outbox
// without a canary: the cell's operator runs none, and a snapshot with a canary root would
// ask it for operator level 2, which it must not act on. Revision 1 holds the snapshot of
// that render, of level 1, its server delivered directly because of the cell.
func TestADeployRenderedWithProgressiveDeliveryReachesAnOperatorCellWithoutACanary(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "canary")
		progressive := renderOf(t, result)
		progressive.ProgressiveDelivery = true
		progressive.PrometheusAddress = "http://prometheus.monitoring:9090"
		result.Snapshot = manifests.SnapshotOf{Input: progressive}
		text, err := manifests.Render(progressive)
		if err != nil {
			t.Fatalf("render the progressive build: %v", err)
		}
		result.Manifests = text
		env := f.registered(t, build)

		if err := f.router.Activate(asTenant(doutTenant), build, result); err != nil {
			t.Fatalf("activate: %v", err)
		}
		if got := f.gitOps.builds(); len(got) != 0 {
			t.Fatalf("builds sent to the GitOps path = %v, want none", got)
		}
		state, _, revision := f.operationOf(t, env, release.DeployOperationID(build.ID))
		if state != "in_flight" || revision == nil || *revision != 1 {
			t.Fatalf("operation = %s, revision %v; want in_flight, 1", state, revision)
		}
		var stored []byte
		if err := f.admin.QueryRow(context.Background(), `SELECT snapshot FROM delivery_revisions
			WHERE environment_uid = $1 AND revision = 1`, env.UID).Scan(&stored); err != nil {
			t.Fatalf("revision 1: %v", err)
		}
		want, err := manifests.RenderSnapshot(progressive)
		if err != nil {
			t.Fatalf("render the snapshot: %v", err)
		}
		if got := store.SnapshotDigest(stored); got != store.SnapshotDigest(want) {
			t.Fatalf("snapshot of revision 1 has digest %s, want the render's %s", got, store.SnapshotDigest(want))
		}
		level, err := manifests.SnapshotOperatorLevel(stored)
		if err != nil || level != 1 {
			t.Fatalf("operator level of revision 1 = %d, %v; want 1, a cell that runs no canary", level, err)
		}
		if !bytes.Contains(stored, []byte(`"directReason":"cellLevel"`)) {
			t.Fatalf("revision 1 delivers no workload directly because of the cell:\n%s", stored)
		}
	})
}

// The same deploy asked again for the release it recorded gets the same revision back, and
// the outbox gains no command.
func TestDeployAskedAgainForItsReleaseGetsTheSameRevision(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "replay")
		env := f.registered(t, build)

		first, err := f.deploy.Deploy(asTenant(doutTenant), build, result)
		if err != nil {
			t.Fatalf("deploy: %v", err)
		}
		if first.Outcome != ports.DeliveryRequestStarted || first.Revision != 1 || first.EnvironmentUID != env.UID ||
			first.OperationID != release.DeployOperationID(build.ID) || first.ReleaseID == "" {
			t.Fatalf("deploy = %+v, want started at revision 1 of %s", first, env.UID)
		}
		again, err := f.deploy.Request(asTenant(doutTenant), release.DeployRequest{Build: build, ReleaseID: first.ReleaseID, Render: renderOf(t, result)})
		if err != nil {
			t.Fatalf("ask again: %v", err)
		}
		if again.Outcome != ports.DeliveryRequestReplayed || again.Revision != 1 || again.State != ports.DeliveryOperationInFlight ||
			again.OperationID != first.OperationID || again.ReleaseID != first.ReleaseID {
			t.Fatalf("asked again = %+v, want replayed at revision 1", again)
		}
		if all, _ := f.commandsOf(t, env); all != 1 || f.lastRevision(t, env) != 1 {
			t.Fatalf("commands %d and last revision %d after the replay, want 1 and 1", all, f.lastRevision(t, env))
		}

		// The same build and release with another render asks for other content under the
		// same operation: a conflict, not a replay.
		changed := renderOf(t, result)
		changed.Apps = append([]manifests.AppManifestInput(nil), changed.Apps...)
		changed.Apps[0].Port = 9090
		_, err = f.deploy.Request(asTenant(doutTenant), release.DeployRequest{Build: build, ReleaseID: first.ReleaseID, Render: changed})
		if !errors.Is(err, ports.ErrDeliveryOperationConflict) {
			t.Fatalf("asked again with another render = %v, want the delivery operation conflict", err)
		}
		if all, _ := f.commandsOf(t, env); all != 1 {
			t.Fatalf("commands after the conflicting request = %d, want 1", all)
		}
	})
}

// A build activated again records another release under the deploy's operation ID: the
// outbox refuses it (LD002), the transaction leaves no second release, and the answer is a
// 409 that names the conflict, never the first release reused in silence.
func TestDeployThatRecordsAnotherReleaseUnderItsOperationFailsLoudly(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "conflict")
		env := f.registered(t, build)
		if _, err := f.deploy.Deploy(asTenant(doutTenant), build, result); err != nil {
			t.Fatalf("first deploy: %v", err)
		}

		err := f.router.Activate(asTenant(doutTenant), build, result)
		if !errors.Is(err, ports.ErrDeliveryOperationConflict) || !errors.Is(err, loopruntimeerrors.ErrDeliveryOperationConflict) {
			t.Fatalf("second activation = %v, want the delivery operation conflict", err)
		}
		if got := errorshttp.Status(err); got != http.StatusConflict {
			t.Fatalf("status of the conflict = %d, want 409", got)
		}
		if _, ok := errorshttp.RetryAfterSeconds(err); ok {
			t.Fatal("the conflict asks for a retry; the same request gets it again")
		}
		if ids, _ := f.releasesOf(t, build.ID); len(ids) != 1 {
			t.Fatalf("releases after the refused activation = %v, want the first only", ids)
		}
		if all, _ := f.commandsOf(t, env); all != 1 {
			t.Fatalf("commands after the refused activation = %d, want 1", all)
		}
	})
}

// A registered environment that recovers from a database restore takes no deploy: the
// outbox refuses it (LD020), nothing of the deploy is left, and the answer is a 503 with the
// Retry-After of one observation timeout.
func TestDeployOfARecoveringEnvironmentIsRefusedWithRetryAfter(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "recovering")
		env := f.registered(t, build)
		if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET recovery_mode = 'recovering'
			WHERE environment_uid = $1`, env.UID); err != nil {
			t.Fatalf("put the environment in recovery: %v", err)
		}

		err := f.router.Activate(asTenant(doutTenant), build, result)
		if !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) || !errors.Is(err, loopruntimeerrors.ErrEnvironmentRecovering) {
			t.Fatalf("activation = %v, want the environment recovering", err)
		}
		if errors.Is(err, deploycontracts.ErrActivationAlreadyHandled) {
			t.Fatal("the activator ended the deploy itself; the orchestrator fails the build with the refusal's code")
		}
		if got := errorshttp.Status(err); got != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", got)
		}
		if got, ok := errorshttp.RetryAfterSeconds(err); !ok || got != int(store.DefaultObservationTimeout/time.Second) {
			t.Fatalf("Retry-After = %d, %v; want the observation timeout, %v", got, ok, store.DefaultObservationTimeout)
		}
		if ids, _ := f.releasesOf(t, build.ID); len(ids) != 0 {
			t.Fatalf("releases after the refusal = %v, want none", ids)
		}
		if n := f.operationsOfTenant(t); n != 0 {
			t.Fatalf("operations after the refusal = %d, want none", n)
		}
	})
}

// A registered environment whose deletion was recorded takes no deploy: the outbox refuses
// it (LD040), nothing of the deploy is left, and the answer is a 409 PROJECT_BEING_DELETED
// with no Retry-After, which the build orchestrator ends the build on instead of retrying.
func TestDeployOfAnEnvironmentBeingDeletedIsRefusedAsAConflict(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "deleting")
		env := f.registered(t, build)
		f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "deploy-after-delete"))
		operations := f.operationsOfTenant(t)

		err := f.router.Activate(asTenant(doutTenant), build, result)
		if !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) || !errors.Is(err, loopruntimeerrors.ErrProjectBeingDeleted) {
			t.Fatalf("activation = %v, want the environment being deleted", err)
		}
		if errors.Is(err, deploycontracts.ErrActivationAlreadyHandled) {
			t.Fatal("the activator ended the deploy itself; the orchestrator fails the build with the refusal's code")
		}
		if got := errorshttp.Status(err); got != http.StatusConflict {
			t.Fatalf("status = %d, want 409", got)
		}
		if _, ok := errorshttp.RetryAfterSeconds(err); ok {
			t.Fatal("the refusal carries a Retry-After; a deleted environment never takes the deploy")
		}
		if ids, _ := f.releasesOf(t, build.ID); len(ids) != 0 {
			t.Fatalf("releases after the refusal = %v, want none", ids)
		}
		if n := f.operationsOfTenant(t); n != operations {
			t.Fatalf("operations after the refusal = %d, want the %d of the deletion", n, operations)
		}
	})
}

// Two deploys asked at once while another operation runs both wait: the environment's lock
// orders them, the later one supersedes the earlier, and the outbox still holds the one
// command of the operation in flight.
func TestDeploysAskedWhileAnotherRunsWaitAndTheNewestWins(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		running, runningResult := f.completedBuild(t, "shop", "race")
		env := f.registered(t, running)
		if _, err := f.deploy.Deploy(asTenant(doutTenant), running, runningResult); err != nil {
			t.Fatalf("deploy in flight: %v", err)
		}
		b, bResult := f.completedBuild(t, "shop", "race")
		c, cResult := f.completedBuild(t, "shop", "race")

		var wg sync.WaitGroup
		answers := make([]release.DeployAnswer, 2)
		errs := make([]error, 2)
		for i, pair := range []struct {
			build  deploycontracts.ActivationBuild
			result deploycontracts.BuildCallbackRequest
		}{{b, bResult}, {c, cResult}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				answers[i], errs[i] = f.deploy.Deploy(asTenant(doutTenant), pair.build, pair.result)
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("deploy %d: %v", i, err)
			}
			if answers[i].Outcome != ports.DeliveryRequestPending || answers[i].Revision != 0 {
				t.Fatalf("deploy %d = %+v, want pending with no revision", i, answers[i])
			}
		}
		states := map[string]int{}
		for _, build := range []deploycontracts.ActivationBuild{b, c} {
			state, _, revision := f.operationOf(t, env, release.DeployOperationID(build.ID))
			if revision != nil {
				t.Fatalf("waiting deploy of %s has revision %d", build.ID, *revision)
			}
			states[state]++
		}
		if states["pending"] != 1 || states["superseded"] != 1 {
			t.Fatalf("states of the two waiting deploys = %v, want one pending and one superseded", states)
		}
		if state, _, _ := f.operationOf(t, env, release.DeployOperationID(running.ID)); state != "in_flight" {
			t.Fatalf("the deploy in flight is %s", state)
		}
		if all, _ := f.commandsOf(t, env); all != 1 || f.lastRevision(t, env) != 1 {
			t.Fatalf("commands %d and last revision %d, want 1 and 1", all, f.lastRevision(t, env))
		}
	})
}

// A rollback of an environment registered for delivery is refused until the outbox carries
// it: it never falls back to GitOps, whose Application the environment does not have.
func TestRollbackOfARegisteredEnvironmentIsRefusedAndNeverTakesGitOps(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, _ := f.completedBuild(t, "shop", "rollback")
		f.registered(t, build)
		req := deploycontracts.RollbackDeliveryRequest{TenantID: doutTenant, ProjectID: build.ProjectID, Environment: build.Environment}

		if err := f.router.RefuseRollback(asTenant(doutTenant), req.TenantID, req.ProjectID, req.Environment); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
			t.Fatalf("refuse rollback = %v, want ErrDeliveryOperationNotSupported", err)
		}
		if err := f.router.Rollback(asTenant(doutTenant), req); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
			t.Fatalf("rollback = %v, want ErrDeliveryOperationNotSupported", err)
		}
		if err := f.router.AwaitRollback(asTenant(doutTenant), req); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
			t.Fatalf("await rollback = %v, want ErrDeliveryOperationNotSupported", err)
		}
		if _, err := f.router.RollbackConverged(asTenant(doutTenant), req); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
			t.Fatalf("rollback converged = %v, want ErrDeliveryOperationNotSupported", err)
		}
	})
}

// A result without the render input cannot make the snapshot: the deploy fails and records
// nothing, instead of sending the cell a revision of other content.
func TestDeployWithoutTheRenderInputFailsAndRecordsNothing(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "norender")
		f.registered(t, build)
		result.Snapshot = nil

		if err := f.router.Activate(asTenant(doutTenant), build, result); err == nil {
			t.Fatal("activation without the render input succeeded")
		}
		if ids, _ := f.releasesOf(t, build.ID); len(ids) != 0 {
			t.Fatalf("releases = %v, want none", ids)
		}
		if n := f.operationsOfTenant(t); n != 0 {
			t.Fatalf("operations = %d, want none", n)
		}
	})
}

// The release of a deploy through the outbox is told from a release of GitOps: the reconcile
// completes its build after a crash, and the release reaper never times it out, because its
// operation ends it. (The staleness of a GitOps release is the reaper's own tests'; the scan
// is capped at the 100 oldest rows of the whole database, so it is not asserted here.)
func TestReleaseOfADeliveryOperationIsDeliveredAndNeverStale(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		build, result := f.completedBuild(t, "shop", "reaper")
		f.registered(t, build)
		answer, err := f.deploy.Deploy(asTenant(doutTenant), build, result)
		if err != nil {
			t.Fatalf("deploy: %v", err)
		}
		gitOpsBuild, _ := f.completedBuild(t, "shop", "reaper-gitops")
		gitOpsRelease := &db.Release{BuildID: gitOpsBuild.ID, TenantID: doutTenant, ProjectID: gitOpsBuild.ProjectID,
			Environment: gitOpsBuild.Environment, CreatedBy: doutOwner, CorrelationID: gitOpsBuild.CorrelationID}
		if err := store.NewReleaseStoreSqlc(f.request).Create(asTenant(doutTenant), f.request, gitOpsRelease); err != nil {
			t.Fatalf("record a GitOps release: %v", err)
		}

		outbox := &store.PostgresDeliveryOutbox{DB: f.pool}
		for releaseID, want := range map[string]bool{answer.ReleaseID: true, gitOpsRelease.ID: false} {
			got, err := outbox.ReleaseHasDeliveryOperation(asTenant(doutTenant), doutTenant, releaseID)
			if err != nil || got != want {
				t.Fatalf("release %s has a delivery operation = %v, %v; want %v", releaseID, got, err, want)
			}
		}

		future := time.Now().Add(time.Hour)
		stale, err := (&store.PostgresStaleScanner{DB: f.pool}).StaleReleaseRows(asTenant(doutTenant), "", future, future)
		if err != nil {
			t.Fatalf("stale releases: %v", err)
		}
		seen := map[string]bool{}
		for _, r := range stale {
			seen[r.ID] = true
		}
		if seen[answer.ReleaseID] {
			t.Fatalf("the release of the outbox's deploy %s is stale", answer.ReleaseID)
		}
	})
}

// releasingSince moves a seeded build into a cell of its own, started an hour ago, so the
// build reaper's scan of that cell sees it past every cutoff and sees nothing else.
func (f deployFixture) releasingSince(t *testing.T, cellID string, builds ...deploycontracts.ActivationBuild) {
	t.Helper()
	for _, b := range builds {
		if _, err := f.admin.Exec(context.Background(),
			`UPDATE builds SET cell_id = $2, started_at = now() - interval '1 hour' WHERE id = $1`, b.ID, cellID); err != nil {
			t.Fatalf("age build %s: %v", b.ID, err)
		}
	}
}

// A RELEASING build whose release a live delivery operation names was handed to the cell:
// the build reaper never times it out, whatever its age, because the reconcile completes it
// and the operation ends the deploy. A RELEASING build of GitOps past its cutoff is stale.
func TestBuildReaperNeverTimesOutABuildWhoseDeployIsInTheOutbox(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		delivered, result := f.completedBuild(t, "shop", "reap-build")
		f.registered(t, delivered)
		if _, err := f.deploy.Deploy(asTenant(doutTenant), delivered, result); err != nil {
			t.Fatalf("deploy: %v", err)
		}
		gitOps, _ := f.completedBuild(t, "shop", "reap-build-gitops")
		cellID := "cell-reaper-" + uuid.NewString()
		f.releasingSince(t, cellID, delivered, gitOps)

		future := time.Now().Add(time.Hour)
		stale, err := (&store.PostgresStaleScanner{DB: f.pool}).StaleBuildRows(asTenant(doutTenant), cellID, store.StaleBuildCutoffs{
			QueuedBefore: future, RunningBefore: future, ReleasingBefore: future, CancellingBefore: future,
		})
		if err != nil {
			t.Fatalf("stale builds: %v", err)
		}
		if len(stale) != 1 || stale[0].ID != gitOps.ID {
			t.Fatalf("stale builds = %+v, want only the GitOps build %s and never the delivered %s", stale, gitOps.ID, delivered.ID)
		}
	})
}

// A refused deploy is asynchronous: its client learns the refusal from the build. The build
// fails at the first refusal; GET /builds/{id} reads deploy_status failed, deploy_error_code
// ENVIRONMENT_RECOVERING and the message, and the stream has one build.failed carrying the
// code and no deploy.sync_failed: a recovering environment refuses
// every retry, and a retry would only end on the attempt cap with a message that names nothing.
func TestARefusedDeployReachesItsClientThroughTheBuild(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		ctx := asTenant(doutTenant)
		build, result := f.completedBuild(t, "shop", "refused")
		env := f.registered(t, build)
		if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET recovery_mode = 'recovering'
			WHERE environment_uid = $1`, env.UID); err != nil {
			t.Fatalf("put the environment in recovery: %v", err)
		}
		t.Cleanup(func() {
			if _, err := f.admin.Exec(context.Background(), `DELETE FROM sse_events WHERE build_id = $1`, build.ID); err != nil {
				t.Errorf("clean up the stream: %v", err)
			}
		})
		buildStore := store.NewBuildStoreSqlc(f.pool)
		orch := builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
			BuildStore:     buildStore,
			ReleaseStore:   store.NewReleaseStoreSqlc(f.pool),
			EnvTargetStore: store.NewPostgresEnvironmentTargetStore(f.pool, f.pool),
			EventStore:     store.NewPostgresEventStore(f.pool, f.pool),
			Sync:           &fakeSyncClient{},
			Locker:         &lock.PoolEnvironmentLocker{Pool: f.pool.Pool},
			GitOps:         &fakeGitOpsPusher{},
			Delivery:       f.router,
		})
		stored, err := buildStore.GetByID(ctx, build.ID)
		if err != nil {
			t.Fatalf("read the build: %v", err)
		}

		if err := orch.RetryReleaseActivation(ctx, stored, result); err == nil {
			t.Fatal("the activation reported success for a deploy the outbox refused")
		}

		handler := buildshttp.NewBuildHandler(&buildsadapter.BuildOrchestratorAdapter{Orch: orch, BuildStore: buildStore}, nil).
			WithReleaseStatuses(store.NewReleaseStoreSqlc(f.pool)).
			WithDeployFailures(store.NewPostgresEventStore(f.pool, f.pool))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/builds/"+build.ID, nil).WithContext(ctx)
		req = routestest.WithChiParam(req, "id", build.ID)
		req = routestest.WithAuth(req, &auth.UserContext{UserID: doutOwner, TenantID: doutTenant, Role: "owner"})
		w := httptest.NewRecorder()
		handler.Get(w, req)
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK {
			t.Fatalf("GET /builds/%s = %d %s", build.ID, w.Code, w.Body.String())
		}
		message, _ := body["error"].(string)
		deployError, _ := body["deploy_error"].(string)
		if body["status"] != "FAILED" || !strings.Contains(message, "[ENVIRONMENT_RECOVERING]") ||
			body["deploy_status"] != "failed" || body["deploy_error_code"] != "ENVIRONMENT_RECOVERING" ||
			!strings.Contains(deployError, "is recovering from a database restore") {
			t.Fatalf("GET /builds/%s = %s, want FAILED, deploy_status failed, deploy_error_code ENVIRONMENT_RECOVERING and a readable deploy_error", build.ID, w.Body.String())
		}
		counts := map[string]int{}
		rows, err := f.admin.Query(context.Background(),
			`SELECT event_type || ':' || coalesce(data->>'reason_code', '') FROM sse_events WHERE build_id = $1`, build.ID)
		if err != nil {
			t.Fatalf("read the stream: %v", err)
		}
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				t.Fatalf("scan the stream: %v", err)
			}
			counts[strings.SplitN(key, ":", 2)[0]]++
			counts[key]++
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read the stream: %v", err)
		}
		if counts["build.failed:ENVIRONMENT_RECOVERING"] != 1 || counts["build.failed"] != 1 || counts["deploy.sync_failed"] != 0 {
			t.Fatalf("stream = %v, want one build.failed with ENVIRONMENT_RECOVERING and no deploy.sync_failed", counts)
		}
	})
}

// refusalOrchestrator is the build orchestrator of a binary: real stores on the fixture's
// pool and the deploy router, which also reads delivered releases.
func (f deployFixture) refusalOrchestrator() (*builds.BuildOrchestrator, *store.BuildStoreSqlc) {
	buildStore := store.NewBuildStoreSqlc(f.pool)
	return builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
		BuildStore:     buildStore,
		ReleaseStore:   store.NewReleaseStoreSqlc(f.pool),
		EnvTargetStore: store.NewPostgresEnvironmentTargetStore(f.pool, f.pool),
		EventStore:     store.NewPostgresEventStore(f.pool, f.pool),
		Sync:           &fakeSyncClient{},
		Locker:         &lock.PoolEnvironmentLocker{Pool: f.pool.Pool},
		GitOps:         &fakeGitOpsPusher{},
		Delivery:       f.router,
	}), buildStore
}

// A second activation of a build whose deploy already committed gets the outbox's conflict:
// its operation asked for the release the first one recorded. The deploy runs, so the build
// is completed, never failed: two activators (an overlap of the leader lease), or one that
// stopped between the commit and marking the build, reach this.
func TestASecondActivationOfADeliveredBuildCompletesIt(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		ctx := asTenant(doutTenant)
		build, result := f.completedBuild(t, "shop", "second-activation")
		f.registered(t, build)
		t.Cleanup(func() {
			if _, err := f.admin.Exec(context.Background(), `DELETE FROM sse_events WHERE build_id = $1`, build.ID); err != nil {
				t.Errorf("clean up the stream: %v", err)
			}
		})
		orch, buildStore := f.refusalOrchestrator()
		before, err := buildStore.GetByID(ctx, build.ID)
		if err != nil {
			t.Fatalf("read the build: %v", err)
		}
		first, err := f.deploy.Deploy(ctx, build, result)
		if err != nil {
			t.Fatalf("the first activation: %v", err)
		}

		if err := orch.RetryReleaseActivation(ctx, before, result); err != nil {
			t.Fatalf("the second activation: %v", err)
		}

		after, err := buildStore.GetByID(ctx, build.ID)
		if err != nil {
			t.Fatalf("read the build: %v", err)
		}
		if after.Status != "SUCCEEDED" {
			t.Fatalf("build = %s, want SUCCEEDED: its deploy committed as release %s", after.Status, first.ReleaseID)
		}
		var failed int
		if err := f.admin.QueryRow(context.Background(),
			`SELECT count(*) FROM sse_events WHERE build_id = $1 AND event_type IN ('build.failed', 'deploy.sync_failed')`, build.ID).Scan(&failed); err != nil {
			t.Fatalf("read the stream: %v", err)
		}
		if ids, _ := f.releasesOf(t, build.ID); failed != 0 || len(ids) != 1 || ids[0] != first.ReleaseID {
			t.Fatalf("%d failure event(s) and releases %v, want none and only %s", failed, ids, first.ReleaseID)
		}
	})
}
