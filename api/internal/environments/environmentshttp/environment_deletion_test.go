// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environmentshttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// fakeEnvironmentDeletions records what the route asks of the deletion scheduler the
// project routes use (#1031).
type fakeEnvironmentDeletions struct {
	active      *ports.ProjectDeletion
	scheduleErr error
	scheduled   []ports.ProjectDeletionRequest
}

func (f *fakeEnvironmentDeletions) ScheduleEnvironment(_ context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	if f.scheduleErr != nil {
		return ports.ProjectDeletion{}, f.scheduleErr
	}
	f.scheduled = append(f.scheduled, in)
	return ports.ProjectDeletion{
		ID: "del-1", TenantID: in.TenantID, ProjectName: in.ProjectName, Environment: in.Environment,
		Environments: []string{in.Environment}, State: "deleting", RequestedAt: time.Unix(0, 0).UTC(), UpdatedAt: time.Unix(0, 0).UTC(),
	}, nil
}

func (f *fakeEnvironmentDeletions) ActiveEnvironment(context.Context, string, string, string) (*ports.ProjectDeletion, error) {
	return f.active, nil
}

func deleteEnvironmentRequest(target, name string) *http.Request {
	req := httptest.NewRequest(http.MethodDelete, target, nil)
	req = routestest.WithChiParam(req, "name", name)
	return routestest.WithAuth(req, routestest.DefaultUserContext())
}

func listed(project, name string) *fakeEnvMgr {
	return &fakeEnvMgr{envs: []EnvironmentEntry{{Name: name, Project: project, Status: "active"}}}
}

// DELETE /api/v1/environments/{name}?project= records the deletion and answers 202 with
// the same body and Location as DELETE /api/v1/projects/{name}/environments/{env}: the
// worker stops the deploys, removes the environment and its GitOps path, and retries.
// Before, the route removed the environment in the request and answered 200.
func TestEnvs_Delete_RecordsTheDeletionAndAnswers202(t *testing.T) {
	deletions := &fakeEnvironmentDeletions{}
	h := NewEnvironmentHandler(listed("web", "staging")).WithDeletions(deletions)
	w := httptest.NewRecorder()

	h.Delete(w, deleteEnvironmentRequest("/api/v1/environments/staging?project=web", "staging"))

	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Location"); got != "/api/v1/project-deletions/del-1" {
		t.Errorf("Location = %q, want the deletion's status URL", got)
	}
	var body ports.ProjectDeletionStatus
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Project != "web" || body.Environment != "staging" || body.StatusURL == "" {
		t.Errorf("body %s is not the deletion of web/staging (%v)", w.Body.String(), err)
	}
	if len(deletions.scheduled) != 1 {
		t.Fatalf("scheduled %d deletions, want 1", len(deletions.scheduled))
	}
	in := deletions.scheduled[0]
	uc := routestest.DefaultUserContext()
	if in.TenantID != uc.TenantID || in.ProjectName != "web" || in.Environment != "staging" || in.RequestedBy != uc.UserID {
		t.Errorf("scheduled %+v, want web/staging for the caller", in)
	}
}

// A repeated DELETE answers the deletion already running, also once the environment has
// left the tenant's list.
func TestEnvs_Delete_RepeatedAnswersTheRunningDeletion(t *testing.T) {
	deletions := &fakeEnvironmentDeletions{active: &ports.ProjectDeletion{ID: "del-0", ProjectName: "web", Environment: "staging", State: "deleting"}}
	h := NewEnvironmentHandler(&fakeEnvMgr{}).WithDeletions(deletions)
	w := httptest.NewRecorder()

	h.Delete(w, deleteEnvironmentRequest("/api/v1/environments/staging?project=web", "staging"))

	if w.Code != http.StatusAccepted || w.Header().Get("Location") != "/api/v1/project-deletions/del-0" {
		t.Fatalf("want 202 with the running deletion, got %d %s", w.Code, w.Header().Get("Location"))
	}
	if len(deletions.scheduled) != 0 {
		t.Errorf("a second deletion was scheduled")
	}
}

func TestEnvs_Delete_UnknownEnvironmentIs404(t *testing.T) {
	deletions := &fakeEnvironmentDeletions{}
	h := NewEnvironmentHandler(listed("web", "staging")).WithDeletions(deletions)
	w := httptest.NewRecorder()

	h.Delete(w, deleteEnvironmentRequest("/api/v1/environments/qa?project=web", "qa"))

	if w.Code != http.StatusNotFound || len(deletions.scheduled) != 0 {
		t.Fatalf("want 404 and nothing scheduled, got %d (%d scheduled)", w.Code, len(deletions.scheduled))
	}
}

// The published loopscale 0.6.2 sends no ?project= when --project is not given. The route
// resolves the project when one project has an environment of that name, and counts the
// request as deprecated.
func TestEnvs_Delete_WithoutProjectResolvesAnUnambiguousName(t *testing.T) {
	deletions := &fakeEnvironmentDeletions{}
	mgr := &fakeEnvMgr{envs: []EnvironmentEntry{{Name: "staging", Project: "web"}, {Name: "qa", Project: "api"}}}
	before := testutil.ToFloat64(metrics.EnvironmentDeleteWithoutProject.WithLabelValues("resolved"))
	h := NewEnvironmentHandler(mgr).WithDeletions(deletions)
	w := httptest.NewRecorder()

	h.Delete(w, deleteEnvironmentRequest("/api/v1/environments/staging", "staging"))

	if w.Code != http.StatusAccepted || len(deletions.scheduled) != 1 || deletions.scheduled[0].ProjectName != "web" {
		t.Fatalf("want 202 for web/staging, got %d %s (%+v)", w.Code, w.Body.String(), deletions.scheduled)
	}
	if got := testutil.ToFloat64(metrics.EnvironmentDeleteWithoutProject.WithLabelValues("resolved")) - before; got != 1 {
		t.Errorf("deprecated requests counted %v, want 1", got)
	}
}

func TestEnvs_Delete_WithoutProjectRefusesAnAmbiguousName(t *testing.T) {
	deletions := &fakeEnvironmentDeletions{}
	mgr := &fakeEnvMgr{envs: []EnvironmentEntry{{Name: "staging", Project: "web"}, {Name: "staging", Project: "api"}}}
	h := NewEnvironmentHandler(mgr).WithDeletions(deletions)
	w := httptest.NewRecorder()

	h.Delete(w, deleteEnvironmentRequest("/api/v1/environments/staging", "staging"))

	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "ENVIRONMENT_AMBIGUOUS") || len(deletions.scheduled) != 0 {
		t.Fatalf("want 400 ENVIRONMENT_AMBIGUOUS and nothing scheduled, got %d %s", w.Code, w.Body.String())
	}
	for _, want := range []string{"api", "web", "--project"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("body %s does not name %q", w.Body.String(), want)
		}
	}
}

func TestEnvs_Delete_WithoutProjectUnknownNameIs404(t *testing.T) {
	h := NewEnvironmentHandler(listed("web", "staging")).WithDeletions(&fakeEnvironmentDeletions{})
	w := httptest.NewRecorder()

	h.Delete(w, deleteEnvironmentRequest("/api/v1/environments/qa", "qa"))

	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d %s", w.Code, w.Body.String())
	}
}

func TestEnvs_Delete_AnUnrecordedDeletionIs503(t *testing.T) {
	h := NewEnvironmentHandler(listed("web", "staging")).WithDeletions(&fakeEnvironmentDeletions{scheduleErr: errors.New("connection refused")})
	w := httptest.NewRecorder()

	h.Delete(w, deleteEnvironmentRequest("/api/v1/environments/staging?project=web", "staging"))

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d %s", w.Code, w.Body.String())
	}
}
