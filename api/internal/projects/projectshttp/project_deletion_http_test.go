// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projectshttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// memoryScheduler keeps one running deletion per project and environment, as the
// operations table does.
type memoryScheduler struct {
	mu        sync.Mutex
	ops       map[string]*ports.ProjectDeletion
	requested []ports.ProjectDeletionRequest
	err       error
}

func (m *memoryScheduler) Schedule(_ context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return ports.ProjectDeletion{}, m.err
	}
	m.requested = append(m.requested, in)
	if m.ops == nil {
		m.ops = map[string]*ports.ProjectDeletion{}
	}
	for _, d := range m.ops {
		if d.TenantID == in.TenantID && d.ProjectName == in.ProjectName && d.Environment == in.Environment && d.State == ports.ProjectDeletionDeleting {
			return *d, nil
		}
	}
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	d := &ports.ProjectDeletion{ID: "0f6c1a52-0000-4000-8000-00000000000" + string(rune('1'+len(m.ops))), TenantID: in.TenantID,
		ProjectID: in.ProjectID, ProjectName: in.ProjectName, Environment: in.Environment,
		State: ports.ProjectDeletionDeleting, RequestedAt: at, UpdatedAt: at}
	m.ops[d.ID] = d
	return *d, nil
}

func (m *memoryScheduler) Get(_ context.Context, tenantID, id string) (*ports.ProjectDeletion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.ops[id]; ok && d.TenantID == tenantID {
		c := *d
		return &c, nil
	}
	return nil, nil
}

func (m *memoryScheduler) ListActive(_ context.Context, tenantID string) ([]ports.ProjectDeletion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ports.ProjectDeletion
	for _, d := range m.ops {
		if d.TenantID == tenantID && d.State == ports.ProjectDeletionDeleting {
			out = append(out, *d)
		}
	}
	return out, nil
}

func deleteRequest(project, env string) *http.Request {
	path := "/api/v1/projects/" + project
	if env != "" {
		path += "/environments/" + env
	}
	req := httptest.NewRequest(http.MethodDelete, path, nil)
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", project)
	if env != "" {
		rctx.URLParams.Add("env", env)
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func deletionHandler(scheduler *memoryScheduler) *ProjectHandler {
	h := NewProjectHandler(&fakeProjectStore{project: &ports.ProjectResult{ID: "p1", Name: "my-api", TeamID: "tn-test-123"}}, &fakeTenantCRMgr{})
	h.SetDeletions(scheduler)
	return h
}

func decodeDeletion(t *testing.T, w *httptest.ResponseRecorder) ports.ProjectDeletionStatus {
	t.Helper()
	var body ports.ProjectDeletionStatus
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %s: %v", w.Body.String(), err)
	}
	return body
}

// DELETE answers at once with the operation that carries the deletion out, and where to
// follow it; the deletion itself runs in the worker (#1011).
func TestDeleteProjectAnswers202WithTheOperation(t *testing.T) {
	for _, tc := range []struct{ name, env string }{{"whole project", ""}, {"one environment", "preview"}} {
		t.Run(tc.name, func(t *testing.T) {
			scheduler := &memoryScheduler{}
			h := deletionHandler(scheduler)
			w := httptest.NewRecorder()

			if tc.env == "" {
				h.Delete(w, deleteRequest("my-api", ""))
			} else {
				h.DeleteEnvironment(w, deleteRequest("my-api", tc.env))
			}

			if w.Code != http.StatusAccepted {
				t.Fatalf("want 202, got %d body=%s", w.Code, w.Body.String())
			}
			body := decodeDeletion(t, w)
			want := "/api/v1/project-deletions/" + body.ID
			if body.ID == "" || body.StatusURL != want || w.Header().Get("Location") != want {
				t.Errorf("id %q, status_url %q, Location %q: want the operation's status path", body.ID, body.StatusURL, w.Header().Get("Location"))
			}
			if body.State != "deleting" || body.Project != "my-api" || body.Environment != tc.env {
				t.Errorf("body %+v", body)
			}
			if got := scheduler.requested[0]; got.TenantID != "tn-test-123" || got.ProjectID != "p1" || got.Environment != tc.env {
				t.Errorf("scheduled %+v", got)
			}
		})
	}
}

// A DELETE repeated while the deletion runs is the same operation, not a second one.
func TestRepeatedDeleteReturnsTheSameOperation(t *testing.T) {
	h := deletionHandler(&memoryScheduler{})
	first, second := httptest.NewRecorder(), httptest.NewRecorder()

	h.Delete(first, deleteRequest("my-api", ""))
	h.Delete(second, deleteRequest("my-api", ""))

	if a, b := decodeDeletion(t, first).ID, decodeDeletion(t, second).ID; a == "" || a != b {
		t.Fatalf("first DELETE gave %q, the second %q: want the same operation", a, b)
	}
}

func TestDeleteOfAMissingProjectIs404(t *testing.T) {
	h := NewProjectHandler(&fakeProjectStore{}, &fakeTenantCRMgr{})
	scheduler := &memoryScheduler{}
	h.SetDeletions(scheduler)
	w := httptest.NewRecorder()

	h.Delete(w, deleteRequest("nonexistent", ""))

	if w.Code != http.StatusNotFound || len(scheduler.requested) != 0 {
		t.Fatalf("want 404 and nothing scheduled, got %d and %v", w.Code, scheduler.requested)
	}
}

func TestDeleteThatCannotBeRecordedIs503(t *testing.T) {
	h := deletionHandler(&memoryScheduler{err: errors.New("connection refused")})
	w := httptest.NewRecorder()

	h.Delete(w, deleteRequest("my-api", ""))

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d body=%s", w.Code, w.Body.String())
	}
}

func getDeletion(h *ProjectHandler, id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/project-deletions/"+id, nil)
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "id", id)
	w := httptest.NewRecorder()
	h.GetDeletion(w, req)
	return w
}

// The operation stays readable after it finishes, so a client that polls late learns it
// is done.
func TestGetDeletionShowsTheOperationUntilAndAfterItIsDone(t *testing.T) {
	scheduler := &memoryScheduler{}
	h := deletionHandler(scheduler)
	accepted := httptest.NewRecorder()
	h.Delete(accepted, deleteRequest("my-api", ""))
	id := decodeDeletion(t, accepted).ID

	scheduler.ops[id].LastError = "the cell-1 API server did not answer"
	running := getDeletion(h, id)
	if running.Code != http.StatusOK || decodeDeletion(t, running).LastError == "" {
		t.Fatalf("running: %d %s", running.Code, running.Body.String())
	}

	done := time.Date(2026, 12, 20, 12, 3, 0, 0, time.UTC)
	scheduler.ops[id].State, scheduler.ops[id].CompletedAt, scheduler.ops[id].LastError = ports.ProjectDeletionDeleted, &done, ""
	finished := decodeDeletion(t, getDeletion(h, id))
	if finished.State != "deleted" || finished.CompletedAt == nil {
		t.Fatalf("finished: %+v", finished)
	}
}

func TestGetDeletionOfAnotherTeamIs404(t *testing.T) {
	scheduler := &memoryScheduler{ops: map[string]*ports.ProjectDeletion{
		"op-b": {ID: "op-b", TenantID: "tn-other", ProjectName: "x", State: ports.ProjectDeletionDeleting},
	}}
	h := deletionHandler(scheduler)

	if w := getDeletion(h, "op-b"); w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d body=%s", w.Code, w.Body.String())
	}
}

// A project being deleted says so in the list and on its own page.
func TestProjectBeingDeletedCarriesItsDeletion(t *testing.T) {
	scheduler := &memoryScheduler{}
	store := &fakeProjectStore{
		project:        &ports.ProjectResult{ID: "p1", Name: "my-api", TeamID: "tn-test-123"},
		projectSummary: []ports.ProjectSummary{{ID: "p1", Name: "my-api"}, {ID: "p2", Name: "my-web"}},
	}
	h := NewProjectHandler(store, &fakeTenantCRMgr{})
	h.SetDeletions(scheduler)
	h.Delete(httptest.NewRecorder(), deleteRequest("my-api", ""))

	req := routestest.WithAuth(httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil), routestest.DefaultUserContext())
	w := httptest.NewRecorder()
	h.List(w, req)
	var list struct {
		Projects []struct {
			Name     string                       `json:"name"`
			Deletion *ports.ProjectDeletionStatus `json:"deletion"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, p := range list.Projects {
		if (p.Name == "my-api") != (p.Deletion != nil) {
			t.Errorf("project %s deletion %+v", p.Name, p.Deletion)
		}
	}

	get := routestest.WithChiParam(routestest.WithAuth(httptest.NewRequest(http.MethodGet, "/api/v1/projects/my-api", nil), routestest.DefaultUserContext()), "name", "my-api")
	w = httptest.NewRecorder()
	h.Get(w, get)
	var one struct {
		Deletion *ports.ProjectDeletionStatus `json:"deletion"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil || one.Deletion == nil || one.Deletion.State != "deleting" {
		t.Errorf("GET /projects/my-api = %s", w.Body.String())
	}
}
