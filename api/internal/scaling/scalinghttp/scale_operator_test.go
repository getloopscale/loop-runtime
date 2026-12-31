// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalinghttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// fakeScaleOperator answers RequestScale with answer and err, and records the requests.
type fakeScaleOperator struct {
	answer   scaling.OperatorScaleAnswer
	err      error
	requests []scaling.OperatorScaleRequest
}

func (f *fakeScaleOperator) RequestScale(_ context.Context, req scaling.OperatorScaleRequest) (scaling.OperatorScaleAnswer, error) {
	f.requests = append(f.requests, req)
	return f.answer, f.err
}

// operatorScale posts body to a handler with the operator o and the GitOps deliverer d, and
// reports how many times the GitOps save ran.
func operatorScale(t *testing.T, o ScaleOperator, d ScaleDeliverer, body string) (*httptest.ResponseRecorder, scaleResponse, int) {
	t.Helper()
	projects := &fakeScaleProjectStore{project: &ports.ProjectResult{ID: "p1", Name: "my-api", TeamID: "tn-test-123"}}
	saves := 0
	h := NewScaleHandler(projects, func(context.Context, ScaleConfigInput) (bool, error) { saves++; return true, nil }, true)
	h.SetDeliverer(d)
	h.SetOperator(o)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/my-api/scale", bytes.NewBufferString(body))
	req.Header.Set("Idempotency-Key", "key-1")
	req = routestest.WithChiParam(routestest.WithAuth(req, routestest.DefaultUserContext()), "name", "my-api")
	w := httptest.NewRecorder()
	h.Scale(w, req)
	var resp scaleResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w, resp, saves
}

// A scale of an environment registered for delivery is asked for through the outbox and
// answered 202 with its operation; nothing is saved or pushed through GitOps.
func TestScaleOfARegisteredEnvironmentAnswersItsOperation(t *testing.T) {
	o := &fakeScaleOperator{answer: scaling.OperatorScaleAnswer{OperationID: "op-1", Changed: true}}
	d := &fakeScaleDeliverer{delivery: scaling.DeliveryApplied}

	w, resp, saves := operatorScale(t, o, d, `{"environment":"production","app":"api","replicas":3}`)

	if w.Code != http.StatusAccepted || resp.Status != "pending" || resp.OperationID != "op-1" {
		t.Fatalf("got %d %+v, want 202 pending with operation op-1; body=%s", w.Code, resp, w.Body.String())
	}
	if saves != 0 || len(d.calls) != 0 {
		t.Fatalf("GitOps saved %d times and delivered %v for a registered environment", saves, d.calls)
	}
	if len(o.requests) != 1 {
		t.Fatalf("asked the outbox %d times, want once", len(o.requests))
	}
	got := o.requests[0]
	if got.IdempotencyKey != "key-1" || got.Config.MinReplicas != 3 || got.Config.MaxReplicas != 3 ||
		got.Config.ProjectID != "my-api" || got.Config.Environment != "production" || got.Config.AppName != "api" {
		t.Fatalf("request = %+v, want 3..3 for my-api/production app api under key-1", got)
	}
}

// An environment that is not registered for delivery keeps GitOps: the config is saved,
// pushed and synced as before.
func TestScaleOfAnEnvironmentNotRegisteredKeepsGitOps(t *testing.T) {
	o := &fakeScaleOperator{err: fmt.Errorf("wrapped: %w", scaling.ErrNotRegisteredForDelivery)}
	d := &fakeScaleDeliverer{delivery: scaling.DeliveryApplied}

	w, resp, saves := operatorScale(t, o, d, `{"environment":"production","app":"api","replicas":3}`)

	if w.Code != http.StatusOK || resp.Status != "applied" || resp.OperationID != "" {
		t.Fatalf("got %d %+v, want 200 applied with no operation; body=%s", w.Code, resp, w.Body.String())
	}
	if saves != 1 || len(d.calls) != 1 {
		t.Fatalf("GitOps saved %d times and delivered %v, want once each", saves, d.calls)
	}
}

// The outbox's refusals reach the client as they are; any other failure is a 500, never a
// GitOps push.
func TestScaleOfARegisteredEnvironmentAnswersTheOutboxRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"a conflict of the key", &loopruntimeerrors.LoopRuntimeError{Code: loopruntimeerrors.ErrDeliveryOperationConflict.Code, Message: "another change"}, http.StatusConflict},
		{"a failure", errors.New("connection reset"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeScaleDeliverer{delivery: scaling.DeliveryApplied}
			w, _, saves := operatorScale(t, &fakeScaleOperator{err: tc.err}, d, `{"environment":"production","app":"api","replicas":3}`)
			if w.Code != tc.code || saves != 0 || len(d.calls) != 0 {
				t.Fatalf("got %d with %d saves and deliveries %v, want %d and no GitOps; body=%s", w.Code, saves, d.calls, tc.code, w.Body.String())
			}
		})
	}
}
