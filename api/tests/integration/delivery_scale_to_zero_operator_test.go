// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// Scale to zero on an environment its cell's operator delivers, against a real PostgreSQL:
// the cell does not serve an app at zero yet (#2027), so each path that would ask for it is
// refused with SCALE_TO_ZERO_UNAVAILABLE and a message that says what to set instead.

func requireScaleToZeroRefusal(t *testing.T, err error, app string) {
	t.Helper()
	var lre *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &lre) || lre.Code != manifests.ScaleToZeroUnavailableCode {
		t.Fatalf("%v, want %s", err, manifests.ScaleToZeroUnavailableCode)
	}
	if !strings.Contains(lre.Message, "App '"+app+"'") || !strings.Contains(lre.Message, "min_replicas 0") {
		t.Fatalf("message %q does not name app %s and its min_replicas 0", lre.Message, app)
	}
}

// proPlan answers the Pro plan, which may scale to zero elsewhere: the refusal below is the
// operator cell's, not the plan's.
type proPlan struct{}

func (proPlan) GetTenantPlan(context.Context, string) (string, error) { return "pro", nil }

// POST /scale with min 0 answers 400 and writes nothing: no saved scale, no operation.
func TestAScaleToZeroOfAnOperatorEnvironmentIsRefusedAndWritesNothing(t *testing.T) {
	f := newOperatorScaleFixture(t)
	f.handler.SetPlanTierStore(proPlan{})
	f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.project+"/scale",
		strings.NewReader(`{"environment":"production","app":"web","min":0,"max":3}`)).WithContext(asTenant(doutTenant))
	req.Header.Set("Idempotency-Key", "scale-to-zero")
	req = routestest.WithChiParam(routestest.WithAuth(req, &auth.UserContext{UserID: doutOwner, TenantID: doutTenant, Role: "owner"}), "name", f.project)
	w := httptest.NewRecorder()
	f.handler.Scale(w, req)
	var refusal struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("POST /scale answered %s: %v", w.Body.String(), err)
	}
	if w.Code != http.StatusBadRequest || refusal.Code != manifests.ScaleToZeroUnavailableCode || !strings.Contains(w.Body.String(), "min_replicas 0") {
		t.Fatalf("POST /scale with min 0 = %d %s, want 400 %s saying min_replicas 0", w.Code, w.Body.String(), manifests.ScaleToZeroUnavailableCode)
	}
	var saved, operations int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM app_scaling_config WHERE tenant_id = $1`, doutTenant).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_operations WHERE environment_uid = $1 AND operation_kind = 'scale'`, f.env.UID).Scan(&operations); err != nil {
		t.Fatal(err)
	}
	if saved != 0 || operations != 0 {
		t.Fatalf("a refused scale saved %d configs and asked for %d operations, want none", saved, operations)
	}
}

// The scale's refusal comes from the operator's path itself, with its code and message.
func TestTheOperatorConfigurationRefusesAFloorOfZero(t *testing.T) {
	f := newRollbackFixture(t, "request")
	f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	_, err := f.configurations().Request(asTenant(doutTenant), release.ConfigurationRequest{
		TenantID: doutTenant, ProjectID: f.project, Environment: rollbackEnvironment,
		Kind: ports.DeliveryOperationScale, Configuration: []byte(`{"app":"web","min_replicas":0,"max_replicas":3}`),
		IdempotencyKey: "zero", CorrelationID: "corr-zero",
	})
	requireScaleToZeroRefusal(t, err, "web")
}

// A deploy whose render scales an app to zero is refused when it is asked for, and a rollback
// to a release that does: neither asks for an operation.
func TestADeployAndARollbackToZeroOnAnOperatorCellAreRefused(t *testing.T) {
	f := newRollbackFixture(t, "request")
	v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)

	build, result := f.completedBuild(t, f.project, rollbackEnvironment)
	render := renderOf(t, result)
	render.Apps = append([]manifests.AppManifestInput(nil), render.Apps...)
	render.Apps[0].Autoscaling = &manifests.AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3}
	result.Snapshot = manifests.SnapshotOf{Input: render}
	_, err := f.deploy.Deploy(asTenant(doutTenant), build, result)
	requireScaleToZeroRefusal(t, err, render.Apps[0].Name)

	// v1 as an older configuration renders it: at zero.
	zero := f.renders[v1]
	zero.Apps = append([]manifests.AppManifestInput(nil), zero.Apps...)
	zero.Apps[0].Autoscaling = &manifests.AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3}
	f.renders[v1] = zero
	_, err = f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(v1))
	requireScaleToZeroRefusal(t, err, zero.Apps[0].Name)
}

// A change rendered when it starts, on a release whose render scales an app to zero (an older
// configuration), fails with the refusal as its reason: ErrDeliveryRenderRefused.
func TestAChangeRenderedAtZeroOnAnOperatorCellFailsWithTheRefusal(t *testing.T) {
	f := newOperatorScaleFixture(t)
	v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	zero := f.renders[v1]
	zero.Apps = append([]manifests.AppManifestInput(nil), zero.Apps...)
	zero.Apps[0].Autoscaling = &manifests.AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3}
	f.renders[v1] = zero

	configuration, err := ports.CanonicalPauseConfiguration(ports.DeliveryOperationPause)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := f.configurations().Request(asTenant(doutTenant), release.ConfigurationRequest{
		TenantID: doutTenant, ProjectID: f.project, Environment: rollbackEnvironment,
		Kind: ports.DeliveryOperationPause, Configuration: configuration, IdempotencyKey: "pause-at-zero", CorrelationID: "corr-pause-at-zero",
	})
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err := f.worker.Pass(context.Background()); err != nil {
		t.Fatalf("decision pass: %v", err)
	}
	f.wantState(t, f.env, answer.OperationID, "failed")
	events := f.events(t, f.env, answer.OperationID)
	if len(events) != 1 || events[0].Type != "pause.failed" {
		t.Fatalf("events = %+v, want one pause.failed", events)
	}
	if reason, _ := events[0].Payload["reason"].(string); !strings.Contains(reason, manifests.ScaleToZeroUnavailableCode) || !strings.Contains(reason, "min_replicas 0") {
		t.Fatalf("pause.failed payload %v, want a reason with %s and min_replicas 0", events[0].Payload, manifests.ScaleToZeroUnavailableCode)
	}
}
