// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deliverydecision"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/scaling/scalinghttp"
)

// The scale of an environment registered for delivery, against a real PostgreSQL: POST
// /scale asks for a scale operation through the outbox and saves the config in the same
// transaction, the decision worker renders the operation's revision with the operator's
// render, and the revision's snapshot holds the canonical ScaledObject at the new count.
// Nothing is pushed to GitOps.

type operatorScaleFixture struct {
	*rollbackFixture
	handler *scalinghttp.ScaleHandler
	worker  *deliverydecision.Worker
}

func newOperatorScaleFixture(t *testing.T) operatorScaleFixture {
	t.Helper()
	f := newRollbackFixture(t, "request")
	t.Cleanup(func() {
		if _, err := f.admin.Exec(context.Background(), `DELETE FROM app_scaling_config WHERE tenant_id = $1`, doutTenant); err != nil {
			t.Errorf("cleanup app_scaling_config: %v", err)
		}
	})
	configs := store.NewPostgresScalingStore(f.pool)
	apply := func(ctx context.Context, in scalinghttp.ScaleConfigInput) (bool, error) {
		t.Fatalf("the GitOps save ran for %s/%s, which is registered for delivery", in.ProjectID, in.Environment)
		return false, nil
	}
	// A cell its operator delivers to runs KEDA, so the handler does not refuse a floor of 0
	// before the operator's path does.
	handler := scalinghttp.NewScaleHandler(&store.PostgresProjectStore{DB: f.pool}, apply, true)
	handler.SetOperator(&release.OperatorScale{
		Configuration: release.NewOperatorConfiguration(release.OperatorConfigurationDeps{
			Outbox: &store.PostgresDeliveryOutbox{DB: f.pool, RendersStartingOperations: true}, Pool: f.pool.Pool,
		}),
		Configs: configs,
	})
	workerPool := &db.PgxAdapter{Pool: f.worker}
	worker := &deliverydecision.Worker{
		Store: f.deliveryOutboxFixture.renders(),
		Renderer: &release.OperatorRender{
			Releases: store.NewReleaseStoreSqlc(workerPool), Inputs: f.renders,
			Pause: &store.PostgresDeliveryOutbox{DB: workerPool}, Reader: workerPool,
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return operatorScaleFixture{rollbackFixture: f, handler: handler, worker: worker}
}

type scaleAnswer struct {
	Status      string `json:"status"`
	OperationID string `json:"operation_id"`
}

// scale sends POST /api/v1/projects/shop/scale as the tenant's owner.
func (f operatorScaleFixture) scale(t *testing.T, body, idempotencyKey string) (int, scaleAnswer) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.project+"/scale", bytes.NewBufferString(body)).
		WithContext(asTenant(doutTenant))
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	req = routestest.WithChiParam(routestest.WithAuth(req, &auth.UserContext{UserID: doutOwner, TenantID: doutTenant, Role: "owner"}), "name", f.project)
	w := httptest.NewRecorder()
	f.handler.Scale(w, req)
	var got scaleAnswer
	if w.Code == http.StatusAccepted {
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("POST /scale answered %s: %v", w.Body.String(), err)
		}
	} else {
		t.Logf("POST /scale = %d %s", w.Code, w.Body.String())
	}
	return w.Code, got
}

// savedScale is the app's saved min and max.
func (f operatorScaleFixture) savedScale(t *testing.T, app string) (minReplicas, maxReplicas int) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT min_replicas, max_replicas FROM app_scaling_config
		WHERE tenant_id = $1 AND project_id = $2 AND environment = $3 AND app_name = $4`,
		doutTenant, f.project, rollbackEnvironment, app).Scan(&minReplicas, &maxReplicas); err != nil {
		t.Fatalf("the saved scale of %s: %v", app, err)
	}
	return minReplicas, maxReplicas
}

// scaledObject is the ScaledObject of the operation's revision's snapshot.
func (f operatorScaleFixture) scaledObject(t *testing.T, operationID string) map[string]any {
	t.Helper()
	var raw []byte
	if err := f.admin.QueryRow(context.Background(), `SELECT r.snapshot FROM delivery_revisions r
		JOIN delivery_operations o ON o.environment_uid = r.environment_uid AND o.revision = r.revision
		WHERE o.environment_uid = $1 AND o.operation_id = $2`, f.env.UID, operationID).Scan(&raw); err != nil {
		t.Fatalf("the revision of operation %s: %v", operationID, err)
	}
	var snapshot struct {
		Objects []struct {
			Manifest map[string]any `json:"manifest"`
		} `json:"objects"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("the snapshot of operation %s: %v", operationID, err)
	}
	for _, o := range snapshot.Objects {
		if o.Manifest["kind"] == "ScaledObject" {
			return o.Manifest
		}
	}
	t.Fatalf("the snapshot of operation %s has no ScaledObject: %s", operationID, raw)
	return nil
}

// A scale of a registered environment answers 202 with its operation, saves the config, and
// the decision worker renders a revision whose canonical ScaledObject holds the app at 3:
// minReplicaCount and maxReplicaCount both 3, for a fixed count.
func TestScaleOfARegisteredEnvironmentIsARevisionWithTheCanonicalScaledObject(t *testing.T) {
	f := newOperatorScaleFixture(t)
	f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)

	code, answer := f.scale(t, `{"environment":"production","app":"web","replicas":3}`, "scale-to-3")
	if code != http.StatusAccepted || answer.Status != "pending" || answer.OperationID == "" {
		t.Fatalf("POST /scale = %d %+v, want 202 pending with an operation_id", code, answer)
	}
	var kind string
	if err := f.admin.QueryRow(context.Background(), `SELECT operation_kind FROM delivery_operations
		WHERE environment_uid = $1 AND operation_id = $2`, f.env.UID, answer.OperationID).Scan(&kind); err != nil || kind != string(ports.DeliveryOperationScale) {
		t.Fatalf("operation %s: kind %q, %v; want a scale", answer.OperationID, kind, err)
	}
	if minReplicas, maxReplicas := f.savedScale(t, "web"); minReplicas != 3 || maxReplicas != 3 {
		t.Fatalf("saved scale = %d..%d, want 3..3", minReplicas, maxReplicas)
	}

	if _, err := f.worker.Pass(context.Background()); err != nil {
		t.Fatalf("decision pass: %v", err)
	}

	spec, _ := f.scaledObject(t, answer.OperationID)["spec"].(map[string]any)
	if spec["minReplicaCount"] != float64(3) || spec["maxReplicaCount"] != float64(3) {
		t.Fatalf("ScaledObject spec = %v, want minReplicaCount = maxReplicaCount = 3", spec)
	}
	if got := f.gitOps.builds(); len(got) != 0 {
		t.Fatalf("GitOps delivered %v for a registered environment", got)
	}
}

// A scale sent again with its Idempotency-Key answers its operation and saves nothing: a scale
// to 5 asked for in between stays saved, so the next deploy and rollback render 5.
func TestAScaleSentAgainKeepsTheLaterScaleSaved(t *testing.T) {
	f := newOperatorScaleFixture(t)
	f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)

	_, first := f.scale(t, `{"environment":"production","app":"web","replicas":3}`, "k1")
	if code, _ := f.scale(t, `{"environment":"production","app":"web","replicas":5}`, "k2"); code != http.StatusAccepted {
		t.Fatalf("POST /scale to 5 = %d, want 202", code)
	}
	code, again := f.scale(t, `{"environment":"production","app":"web","replicas":3}`, "k1")

	if code != http.StatusAccepted || again.OperationID != first.OperationID {
		t.Fatalf("POST /scale sent again = %d %+v, want 202 with operation %s", code, again, first.OperationID)
	}
	if minReplicas, maxReplicas := f.savedScale(t, "web"); minReplicas != 5 || maxReplicas != 5 {
		t.Fatalf("saved scale = %d..%d after the replay, want the later 5..5", minReplicas, maxReplicas)
	}
}

// paused pauses the environment through the outbox and ends the pause's operation as the cell
// and the decision worker end it, so the environment's effective pause is a pause.
func (f operatorScaleFixture) paused(t *testing.T) {
	t.Helper()
	configuration, err := ports.CanonicalPauseConfiguration(ports.DeliveryOperationPause)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := release.NewOperatorConfiguration(release.OperatorConfigurationDeps{
		Outbox: &store.PostgresDeliveryOutbox{DB: f.pool, RendersStartingOperations: true}, Pool: f.pool.Pool,
	}).Request(asTenant(doutTenant), release.ConfigurationRequest{
		TenantID: doutTenant, ProjectID: f.project, Environment: rollbackEnvironment,
		Kind: ports.DeliveryOperationPause, Configuration: configuration, IdempotencyKey: "pause", CorrelationID: "corr-pause",
	})
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err := f.worker.Pass(context.Background()); err != nil {
		t.Fatalf("decision pass: %v", err)
	}
	f.ended(t, answer.OperationID, ports.DeliveryTransitionSucceeded)
}

// renderedRevision runs a pass of the decision worker and returns the revision the operation
// holds then: an operation asked for with a snapshot of a configuration version that no longer
// holds is rendered when it starts.
func (f operatorScaleFixture) renderedRevision(t *testing.T, operationID string) int64 {
	t.Helper()
	if _, err := f.worker.Pass(context.Background()); err != nil {
		t.Fatalf("decision pass: %v", err)
	}
	var revision *int64
	if err := f.admin.QueryRow(context.Background(), `SELECT revision FROM delivery_operations
		WHERE environment_uid = $1 AND operation_id = $2`, f.env.UID, operationID).Scan(&revision); err != nil {
		t.Fatalf("operation %s: %v", operationID, err)
	}
	if revision == nil {
		t.Fatalf("operation %s has no revision after a decision pass", operationID)
	}
	return *revision
}

// A deploy and a rollback of a paused environment are rendered paused: neither resumes it in
// silence. The pause raised the environment's configuration version, so the outbox drops the
// snapshot each was asked with and the decision worker renders it when it starts.
func TestADeployAndARollbackOfAPausedEnvironmentStayPaused(t *testing.T) {
	f := newOperatorScaleFixture(t)
	v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	f.paused(t)

	pausedRender := func(releaseID string) (paused, unpaused string) {
		t.Helper()
		in := f.renders[releaseID]
		raw, err := manifests.RenderSnapshot(in)
		if err != nil {
			t.Fatal(err)
		}
		in.Paused = true
		rawPaused, err := manifests.RenderSnapshot(in)
		if err != nil {
			t.Fatal(err)
		}
		return store.SnapshotDigest(rawPaused), store.SnapshotDigest(raw)
	}

	build, result := f.completedBuild(t, f.project, rollbackEnvironment)
	answer, err := f.deploy.Deploy(asTenant(doutTenant), build, result)
	if err != nil {
		t.Fatalf("deploy of a paused environment: %v", err)
	}
	f.renders[answer.ReleaseID] = renderOf(t, result)
	paused, unpaused := pausedRender(answer.ReleaseID)
	if paused == unpaused {
		t.Fatal("the paused render is the unpaused one: the render does not tell a pause apart")
	}
	deployRevision := f.renderedRevision(t, answer.OperationID)
	if got := f.revisionSnapshotDigest(t, f.env, deployRevision); got != paused {
		t.Fatalf("the deploy's revision %d holds %s, want the paused render %s (unpaused is %s)", deployRevision, got, paused, unpaused)
	}
	f.ended(t, answer.OperationID, ports.DeliveryTransitionSucceeded)

	if _, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(v1)); err != nil {
		t.Fatalf("rollback of a paused environment: %v", err)
	}
	rollbackID, _, _, _ := f.rollbackOperation(t)
	rollbackRevision := f.renderedRevision(t, rollbackID)
	paused, unpaused = pausedRender(v1)
	if got := f.revisionSnapshotDigest(t, f.env, rollbackRevision); got != paused {
		t.Fatalf("the rollback's revision %d holds %s, want v1's paused render %s (unpaused is %s)", rollbackRevision, got, paused, unpaused)
	}
}
