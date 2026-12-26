// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environmentshttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

type placingCreator struct {
	created ports.CreatedEnvironment
	err     error
	calls   int
}

func (c *placingCreator) CreateEnvironment(context.Context, string, string, string) (ports.CreatedEnvironment, error) {
	c.calls++
	return c.created, c.err
}

func createdBody(t *testing.T, h *EnvironmentHandler) (int, map[string]any) {
	t.Helper()
	w := createEnvironment(h, `{"name":"qa","project":"web"}`)
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return w.Code, body
}

func TestCreateAnswersTheUUIDAndCellOfAnEnvironmentRegisteredForDelivery(t *testing.T) {
	creator := &placingCreator{created: ports.CreatedEnvironment{UID: "0b9c5f0e-2a4d-4f7e-9c11-3d2b7a6e8f90", CellID: "cell-1"}}
	mgr := &fakeEnvMgr{}
	code, body := createdBody(t, NewEnvironmentHandler(mgr).WithEnvironmentCreator(creator))

	if code != http.StatusCreated {
		t.Fatalf("status = %d, body %v", code, body)
	}
	if body["id"] != "0b9c5f0e-2a4d-4f7e-9c11-3d2b7a6e8f90" || body["cell_id"] != "cell-1" {
		t.Errorf("body = %v, want the registered UUID and cell-1", body)
	}
	if creator.calls != 1 {
		t.Errorf("the creator was called %d times, want 1", creator.calls)
	}
}

func TestCreateAnswersOnlyTheCellOfAGitOpsEnvironment(t *testing.T) {
	creator := &placingCreator{created: ports.CreatedEnvironment{CellID: "cell-0"}}
	code, body := createdBody(t, NewEnvironmentHandler(&fakeEnvMgr{}).WithEnvironmentCreator(creator))

	if code != http.StatusCreated {
		t.Fatalf("status = %d, body %v", code, body)
	}
	if _, ok := body["id"]; ok || body["cell_id"] != "cell-0" {
		t.Errorf("body = %v, want cell-0 and no id", body)
	}
}

func TestCreateThroughTheCreatorStillAnswersConflictForAnExistingEnvironment(t *testing.T) {
	creator := &placingCreator{err: ports.ErrEnvironmentExists}
	code, body := createdBody(t, NewEnvironmentHandler(&fakeEnvMgr{}).WithEnvironmentCreator(creator))
	if code != http.StatusConflict {
		t.Errorf("status = %d, body %v, want 409", code, body)
	}
	creator.err = errors.New("cell cell-1: two ClusterCredentials disagree")
	if code, _ := createdBody(t, NewEnvironmentHandler(&fakeEnvMgr{}).WithEnvironmentCreator(creator)); code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 for a failed creation", code)
	}
}

// createdSchema is the schema engine.yaml gives the 201 answer of POST /api/v1/environments.
func createdSchema(t *testing.T) *openapi3.Schema {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromFile("../../../openapi/engine.yaml")
	if err != nil {
		t.Fatalf("load engine.yaml: %v", err)
	}
	created := doc.Paths.Find("/api/v1/environments").Post.Responses.Status(http.StatusCreated)
	if created == nil || created.Value.Content.Get("application/json") == nil {
		t.Fatal("engine.yaml gives the environment create no 201 JSON answer")
	}
	return created.Value.Content.Get("application/json").Schema.Value
}

func TestTheCreateAnswersMeetTheContractEngineYamlStates(t *testing.T) {
	schema := createdSchema(t)
	for name, created := range map[string]ports.CreatedEnvironment{
		"registered for delivery": {UID: "0b9c5f0e-2a4d-4f7e-9c11-3d2b7a6e8f90", CellID: "cell-1"},
		"GitOps cell":             {CellID: "cell-0"},
		"no cell":                 {},
	} {
		code, body := createdBody(t, NewEnvironmentHandler(&fakeEnvMgr{}).WithEnvironmentCreator(&placingCreator{created: created}))
		if code != http.StatusCreated {
			t.Fatalf("%s: status %d", name, code)
		}
		if err := schema.VisitJSON(body); err != nil {
			t.Errorf("%s: the answer %v does not meet engine.yaml: %v", name, body, err)
		}
	}
	for name, body := range map[string]map[string]any{
		"an id that is not a UUID": {"name": "qa", "project": "web", "status": "active", "id": "env-1"},
		"a cell that is not cell-": {"name": "qa", "project": "web", "status": "active", "cell_id": "eu-1"},
		"no status":                {"name": "qa", "project": "web"},
	} {
		if err := schema.VisitJSON(body); err == nil {
			t.Errorf("engine.yaml accepts %s", name)
		}
	}
}
