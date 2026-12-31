// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package pausehttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

type requester struct {
	answer release.ConfigurationAnswer
	err    error
	asked  []release.ConfigurationRequest
}

func (r *requester) Request(_ context.Context, req release.ConfigurationRequest) (release.ConfigurationAnswer, error) {
	r.asked = append(r.asked, req)
	return r.answer, r.err
}

func send(t *testing.T, h *Handler, kind, project, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project+"/"+kind, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", project)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	if kind == "pause" {
		h.Pause(w, req)
	} else {
		h.Resume(w, req)
	}
	return w
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode the error %s: %v", w.Body.String(), err)
	}
	if body.Error.Code != "" {
		return body.Error.Code
	}
	return body.Code
}

// A pause and a resume each ask for the change of configuration of their kind, with its
// canonical configuration and the request's Idempotency-Key, and answer 202 with the operation.
func TestAPauseAndAResumeAskForTheirOperation(t *testing.T) {
	for _, tc := range []struct {
		route         string
		kind          ports.DeliveryOperationKind
		configuration string
	}{
		{"pause", ports.DeliveryOperationPause, `{"paused":true}`},
		{"resume", ports.DeliveryOperationResume, `{"paused":false}`},
	} {
		t.Run(tc.route, func(t *testing.T) {
			r := &requester{answer: release.ConfigurationAnswer{OperationID: "op-1", State: ports.DeliveryOperationStarting}}
			w := send(t, NewHandler(knownProjects{"shop": true}, r), tc.route, "shop", "key-1", `{"environment":"production"}`)
			if w.Code != http.StatusAccepted {
				t.Fatalf("answered %d, want 202: %s", w.Code, w.Body.String())
			}
			var got Accepted
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			want := Accepted{OperationID: "op-1", Project: "shop", Environment: "production", Status: "pending", State: "starting"}
			if got != want {
				t.Errorf("answer %+v, want %+v", got, want)
			}
			if len(r.asked) != 1 {
				t.Fatalf("asked %d times, want once", len(r.asked))
			}
			a := r.asked[0]
			if a.TenantID != routestest.DefaultUserContext().TenantID || a.ProjectID != "shop" || a.Environment != "production" ||
				a.Kind != tc.kind || string(a.Configuration) != tc.configuration || a.IdempotencyKey != "key-1" || a.InTransaction != nil {
				t.Errorf("asked %+v, want a %s of shop/production with %s under key-1", a, tc.kind, tc.configuration)
			}
		})
	}
}

// The pause rule is the requester's: its refusals reach the client with their code, 409 for
// a pause of a paused environment, a resume of a running one, and an environment its cell's
// operator does not deliver.
func TestTheRefusalsOfThePauseRuleAre409(t *testing.T) {
	for _, refusal := range []*loopruntimeerrors.LoopRuntimeError{
		loopruntimeerrors.ErrEnvironmentAlreadyPaused, loopruntimeerrors.ErrEnvironmentNotPaused,
		loopruntimeerrors.ErrPauseNotSupportedOnCell,
	} {
		t.Run(refusal.Code, func(t *testing.T) {
			w := send(t, NewHandler(knownProjects{"shop": true}, &requester{err: refusal}), "pause", "shop", "key-1", `{"environment":"production"}`)
			if w.Code != http.StatusConflict || errorCode(t, w) != refusal.Code {
				t.Fatalf("answered %d %s, want 409 %s", w.Code, w.Body.String(), refusal.Code)
			}
		})
	}
}

// A request is refused before anything is asked for when it has no Idempotency-Key, a body
// that is not one object naming the environment, or a project the tenant does not have.
func TestABadRequestAsksForNothing(t *testing.T) {
	for _, tc := range []struct {
		name, project, key, body string
		status                   int
	}{
		{"no key", "shop", "", `{"environment":"production"}`, http.StatusBadRequest},
		{"no environment", "shop", "k", `{}`, http.StatusBadRequest},
		{"unknown field", "shop", "k", `{"environment":"production","replicas":0}`, http.StatusBadRequest},
		{"two objects", "shop", "k", `{"environment":"a"}{"environment":"b"}`, http.StatusBadRequest},
		{"not JSON", "shop", "k", `production`, http.StatusBadRequest},
		{"too large", "shop", "k", `{"environment":"` + strings.Repeat("a", maxBodyBytes) + `"}`, http.StatusBadRequest},
		{"unknown project", "other", "k", `{"environment":"production"}`, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &requester{}
			w := send(t, NewHandler(knownProjects{"shop": true}, r), "pause", tc.project, tc.key, tc.body)
			if w.Code != tc.status {
				t.Fatalf("answered %d %s, want %d", w.Code, w.Body.String(), tc.status)
			}
			if len(r.asked) != 0 {
				t.Fatalf("asked %+v for a refused request", r.asked)
			}
		})
	}
}
