// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releasehttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

type knownProjects map[string]bool

func (k knownProjects) GetByName(_ context.Context, _, name string) (*ports.ProjectResult, error) {
	if !k[name] {
		return nil, nil
	}
	return &ports.ProjectResult{ID: "prj-" + name, Name: name}, nil
}

type remover struct {
	answer release.RemoveAppAnswer
	err    error
	asked  []release.RemoveAppRequest
}

func (r *remover) RemoveApp(_ context.Context, req release.RemoveAppRequest) (release.RemoveAppAnswer, error) {
	r.asked = append(r.asked, req)
	return r.answer, r.err
}

func removeApp(t *testing.T, h *AppRemovalHandler, project string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/projects/"+project+"/environments/production/apps/web", nil)
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", project)
	rctx.URLParams.Add("env", "production")
	rctx.URLParams.Add("app", "web")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	h.RemoveApp(w, req)
	return w
}

func TestTheRemovalOfTheLastAppIsAccepted(t *testing.T) {
	r := &remover{answer: release.RemoveAppAnswer{OperationID: "op-1", ReleaseID: "rel-1", State: ports.DeliveryOperationState("active")}}
	w := removeApp(t, NewAppRemovalHandler(knownProjects{"shop": true}, r), "shop")

	if w.Code != http.StatusAccepted {
		t.Fatalf("answered %d, want 202: %s", w.Code, w.Body.String())
	}
	var got appRemovalAccepted
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := appRemovalAccepted{OperationID: "op-1", Project: "shop", Environment: "production", App: "web", ReleaseID: "rel-1", State: "active"}
	if got != want {
		t.Errorf("answer %+v, want %+v", got, want)
	}
	asked := release.RemoveAppRequest{TenantID: routestest.DefaultUserContext().TenantID, ProjectID: "shop", Environment: "production", App: "web"}
	if len(r.asked) != 1 || r.asked[0].TenantID != asked.TenantID || r.asked[0].ProjectID != asked.ProjectID ||
		r.asked[0].Environment != asked.Environment || r.asked[0].App != asked.App {
		t.Errorf("asked %+v, want %+v", r.asked, asked)
	}
}

func TestTheRemovalFromAnUnknownProjectIsNotFound(t *testing.T) {
	r := &remover{}
	w := removeApp(t, NewAppRemovalHandler(knownProjects{}, r), "shop")
	if w.Code != http.StatusNotFound {
		t.Fatalf("answered %d, want 404: %s", w.Code, w.Body.String())
	}
	if len(r.asked) != 0 {
		t.Errorf("a removal was asked for an unknown project: %+v", r.asked)
	}
}

func TestARefusedRemovalAnswersItsRefusal(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{&loopruntimeerrors.LoopRuntimeError{Code: loopruntimeerrors.ErrOperationInProgress.Code, Message: "operation op-2 (deploy) is running: wait for it to end and ask for the removal again"},
			http.StatusConflict, loopruntimeerrors.ErrOperationInProgress.Code},
		{loopruntimeerrors.ErrRemovalStale, http.StatusConflict, loopruntimeerrors.ErrRemovalStale.Code},
		{loopruntimeerrors.ErrAppNotLast, http.StatusConflict, loopruntimeerrors.ErrAppNotLast.Code},
		{loopruntimeerrors.ErrAppRemovalNotSupported, http.StatusConflict, loopruntimeerrors.ErrAppRemovalNotSupported.Code},
		{loopruntimeerrors.ErrAppNotFound, http.StatusNotFound, loopruntimeerrors.ErrAppNotFound.Code},
		{errors.New("connection reset"), http.StatusInternalServerError, loopruntimeerrors.ErrInternalError.Code},
	} {
		t.Run(tc.code, func(t *testing.T) {
			w := removeApp(t, NewAppRemovalHandler(knownProjects{"shop": true}, &remover{err: tc.err}), "shop")
			if w.Code != tc.status {
				t.Fatalf("answered %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			var body struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
				Code string `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			code := body.Error.Code
			if code == "" {
				code = body.Code
			}
			if code != tc.code {
				t.Errorf("code %q, want %q: %s", code, tc.code, w.Body.String())
			}
		})
	}
}
