// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentshttp"
	"github.com/getloopscale/loop-runtime/api/internal/environments/pausehttp"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// The pause and the resume through their HTTP handler and the environments list, against a
// real PostgreSQL: the handler asks release.OperatorConfiguration for the operation, and the
// list reads the pause and the components of every environment of the tenant in one query.

type pauseProjects map[string]bool

func (p pauseProjects) GetByName(_ context.Context, _, name string) (*ports.ProjectResult, error) {
	if !p[name] {
		return nil, nil
	}
	return &ports.ProjectResult{ID: "prj-" + name, Name: name}, nil
}

// listedEnvironments stands in for the Tenant CR the environments list starts from.
type listedEnvironments []ports.EnvironmentEntry

func (l listedEnvironments) ListEnvironments(context.Context, string) ([]ports.EnvironmentEntry, error) {
	return append([]ports.EnvironmentEntry(nil), l...), nil
}
func (listedEnvironments) AddEnvironment(context.Context, string, string, string) error { return nil }
func (listedEnvironments) GetEnvironmentDetail(context.Context, string, string, string) (*ports.EnvironmentDetail, error) {
	return nil, nil
}

func (f *rollbackFixture) pauseHTTP(t *testing.T, route, key, environment string) (int, pausehttp.Accepted, string) {
	t.Helper()
	h := pausehttp.NewHandler(pauseProjects{f.project: true}, f.configurations())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.project+"/"+route,
		strings.NewReader(`{"environment":"`+environment+`"}`))
	req.Header.Set("Idempotency-Key", key)
	uc := routestest.DefaultUserContext()
	uc.TenantID = doutTenant
	req = routestest.WithAuth(req.WithContext(tenantScoped(req.Context())), uc)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", f.project)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	if route == "pause" {
		h.Pause(w, req)
	} else {
		h.Resume(w, req)
	}
	var accepted pausehttp.Accepted
	var refused struct {
		Code string `json:"code"`
	}
	if w.Code == http.StatusAccepted {
		if err := json.Unmarshal(w.Body.Bytes(), &accepted); err != nil {
			t.Fatalf("decode the answer %s: %v", w.Body.String(), err)
		}
	} else if err := json.Unmarshal(w.Body.Bytes(), &refused); err != nil {
		t.Fatalf("decode the refusal %s: %v", w.Body.String(), err)
	}
	return w.Code, accepted, refused.Code
}

// tenantScoped scopes ctx to the fixture's tenant, as the tenant middleware does.
func tenantScoped(ctx context.Context) context.Context {
	return dbtx.WithTenantScope(ctx, doutTenant)
}

// listedPause is what the environments list answers of the fixture's environment.
func (f *rollbackFixture) listedPause(t *testing.T) map[string]any {
	t.Helper()
	h := environmentshttp.NewEnvironmentHandler(listedEnvironments{{Name: rollbackEnvironment, Project: f.project, Status: "active"}}).
		WithDeliveryHealth(&store.PostgresDeliveryOutbox{DB: f.pool})
	uc := routestest.DefaultUserContext()
	uc.TenantID = doutTenant
	get := httptest.NewRequest(http.MethodGet, "/api/v1/environments", nil)
	req := routestest.WithAuth(get.WithContext(tenantScoped(get.Context())), uc)
	w := httptest.NewRecorder()
	h.List(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Environments []map[string]any `json:"environments"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Environments) != 1 {
		t.Fatalf("list %s: %v", w.Body.String(), err)
	}
	return body.Environments[0]
}

// A pause answers 202 with its operation, and the same Idempotency-Key answers the same
// operation; a second pause under a new key and a resume of a running environment are 409; the
// list answers paused from the pause's request on, and not paused from the resume's.
func TestDeliveryThePauseAndTheResumeOverHTTP(t *testing.T) {
	f := newRollbackFixture(t, "request")
	f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)

	if got := f.listedPause(t)["paused"]; got != false {
		t.Fatalf("a running environment lists paused %v, want false", got)
	}
	if code, _, refusal := f.pauseHTTP(t, "resume", "resume-0", rollbackEnvironment); code != http.StatusConflict || refusal != loopruntimeerrors.ErrEnvironmentNotPaused.Code {
		t.Fatalf("a resume of a running environment answered %d %s, want 409 %s", code, refusal, loopruntimeerrors.ErrEnvironmentNotPaused.Code)
	}

	code, pause, _ := f.pauseHTTP(t, "pause", "pause-1", rollbackEnvironment)
	if code != http.StatusAccepted || pause.OperationID == "" || pause.Status != "pending" || pause.Environment != rollbackEnvironment {
		t.Fatalf("pause answered %d %+v, want 202 with its operation", code, pause)
	}
	if got := f.listedPause(t)["paused"]; got != true {
		t.Fatalf("after the pause was asked for the environment lists paused %v, want true", got)
	}
	code, again, _ := f.pauseHTTP(t, "pause", "pause-1", rollbackEnvironment)
	if code != http.StatusAccepted || again.OperationID != pause.OperationID {
		t.Fatalf("the same pause sent again answered %d %+v, want 202 with operation %s", code, again, pause.OperationID)
	}
	if code, _, refusal := f.pauseHTTP(t, "pause", "pause-2", rollbackEnvironment); code != http.StatusConflict || refusal != loopruntimeerrors.ErrEnvironmentAlreadyPaused.Code {
		t.Fatalf("a second pause answered %d %s, want 409 %s", code, refusal, loopruntimeerrors.ErrEnvironmentAlreadyPaused.Code)
	}
	if code, _, refusal := f.pauseHTTP(t, "pause", "pause-3", "nowhere"); code != http.StatusConflict || refusal != loopruntimeerrors.ErrPauseNotSupportedOnCell.Code {
		t.Fatalf("a pause of an environment its cell's operator does not deliver answered %d %s, want 409 %s", code, refusal, loopruntimeerrors.ErrPauseNotSupportedOnCell.Code)
	}

	code, resume, _ := f.pauseHTTP(t, "resume", "resume-1", rollbackEnvironment)
	if code != http.StatusAccepted || resume.OperationID == "" || resume.OperationID == pause.OperationID {
		t.Fatalf("resume answered %d %+v, want 202 with an operation of its own", code, resume)
	}
	if got := f.listedPause(t)["paused"]; got != false {
		t.Fatalf("after the resume was asked for the environment lists paused %v, want false", got)
	}
}

// The list's query reads each environment's pause as PauseState reads it: never paused, a
// pause waiting for its render, a pause that succeeded, a pause that failed, and a resume
// waiting after a pause that succeeded. It answers the components of the last status the cell
// reported for the active revision, and none for an environment whose cell reported none.
func TestDeliveryTheListedPauseIsThePauseStateOfEachEnvironment(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	deployedEnv := func(name string) ports.DeliveryEnvironment {
		env := f.environment(t, doutTenant, name, "cell-0")
		deploy := uuid.NewString()
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, deploy, "v1"))
		f.succeed(t, env, deploy)
		return env
	}
	envs := map[string]ports.DeliveryEnvironment{}
	want := map[string]ports.DeliveryPauseState{}

	envs["never"] = deployedEnv("pause-never")
	want["never"] = ports.DeliveryPauseState{}

	envs["asked"] = deployedEnv("pause-asked")
	f.ask(t, change(envs["asked"], ports.DeliveryOperationPause, uuid.NewString(), 1))
	want["asked"] = ports.DeliveryPauseState{Requested: true}

	envs["paused"] = deployedEnv("pause-done")
	paused := uuid.NewString()
	f.ask(t, change(envs["paused"], ports.DeliveryOperationPause, paused, 1))
	f.rendered(t, envs["paused"], "paused")
	f.succeed(t, envs["paused"], paused)
	want["paused"] = ports.DeliveryPauseState{Requested: true, Effective: true}

	envs["failed"] = deployedEnv("pause-failed")
	f.ask(t, change(envs["failed"], ports.DeliveryOperationPause, uuid.NewString(), 1))
	f.failRender(t, f.renderInput(t, envs["failed"]), "the render failed")
	want["failed"] = ports.DeliveryPauseState{}

	envs["resuming"] = deployedEnv("pause-resuming")
	resumed := uuid.NewString()
	f.ask(t, change(envs["resuming"], ports.DeliveryOperationPause, resumed, 1))
	f.rendered(t, envs["resuming"], "paused")
	f.succeed(t, envs["resuming"], resumed)
	f.ask(t, change(envs["resuming"], ports.DeliveryOperationResume, uuid.NewString(), 2))
	want["resuming"] = ports.DeliveryPauseState{Effective: true}

	// The cell reports the components of the paused environment's active revision.
	reported := envs["paused"]
	active := *f.activeRevision(t, reported)
	st := f.status(t, reported, "uid-"+paused, f.version(t, reported), active, true)
	st.Components = []ports.DeliveryComponent{{Name: "web", Role: "server-direct", Epoch: reported.PlacementEpoch,
		Revision: active, Generation: active, State: "Paused", Reason: "PausedAtZero"}}
	f.report(t, st)

	health, err := f.outbox.EnvironmentsHealth(asTenant(doutTenant), doutTenant)
	if err != nil {
		t.Fatalf("read the environments' health: %v", err)
	}
	byName := map[string]ports.DeliveryEnvironmentHealth{}
	for _, h := range health {
		byName[h.Environment] = h
	}
	for name, env := range envs {
		single, err := f.outbox.PauseState(asTenant(doutTenant), f.request, doutTenant, env.UID, uuid.NewString())
		if err != nil {
			t.Fatalf("%s: read the pause: %v", name, err)
		}
		listed, ok := byName[env.Environment]
		if !ok {
			t.Fatalf("%s: the list's query does not answer the environment %s", name, env.Environment)
		}
		if listed.Pause != single || single != want[name] {
			t.Errorf("%s: listed %+v, PauseState %+v, want both %+v", name, listed.Pause, single, want[name])
		}
		if name == "paused" {
			if !listed.ComponentsReported || len(listed.Components) != 1 || listed.Components[0].State != "Paused" {
				t.Errorf("%s: components %+v (reported %v), want web Paused", name, listed.Components, listed.ComponentsReported)
			}
		} else if listed.ComponentsReported {
			t.Errorf("%s: components %+v, want none: the cell reported no status of the active revision", name, listed.Components)
		}
	}
}
