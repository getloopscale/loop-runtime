// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environmentshttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

type fakeDeliveryHealth struct {
	out []ports.DeliveryEnvironmentHealth
	err error
}

func (f fakeDeliveryHealth) EnvironmentsHealth(context.Context, string) ([]ports.DeliveryEnvironmentHealth, error) {
	return f.out, f.err
}

// The list answers whether each environment is paused, the pause its owner asked for, and
// the components its cell last reported for its active revision. An environment delivered
// through GitOps is never paused and has no components; one whose cell has not reported its
// active revision has none either.
func TestEnvs_List_AnswersThePauseAndTheComponentsOfEachEnvironment(t *testing.T) {
	mgr := &fakeEnvMgr{envs: []EnvironmentEntry{
		{Name: "production", Project: "web", Status: "active"},
		{Name: "staging", Project: "web", Status: "active"},
		{Name: "production", Project: "api", Status: "active"},
		{Name: "production", Project: "legacy", Status: "active"}, // delivered through GitOps
	}}
	health := fakeDeliveryHealth{out: []ports.DeliveryEnvironmentHealth{
		{
			ProjectID: "web", Environment: "production",
			Pause:              ports.DeliveryPauseState{Requested: true, Effective: true},
			ComponentsReported: true,
			Components: []ports.DeliveryComponent{
				{Name: "web-api", Role: "server", State: "Paused", Reason: "PausedAtZero", Revision: 3},
				{Name: "web-jobs", Role: "worker", State: "Paused"},
			},
		},
		// Asked to pause, not paused yet: the list answers the pause asked for.
		{ProjectID: "web", Environment: "staging", Pause: ports.DeliveryPauseState{Requested: true}},
		{ProjectID: "api", Environment: "production", ComponentsReported: true, Components: []ports.DeliveryComponent{
			{Name: "api-web", State: "Ready", Reason: "AllComponentsCertified"},
		}},
	}}

	envs := listEnvironments(t, NewEnvironmentHandler(mgr).WithDeliveryHealth(health))

	wantPaused := []bool{true, true, false, false}
	for i, want := range wantPaused {
		if got, ok := envs[i]["paused"]; !ok || got != want {
			t.Errorf("%v/%v paused = %v (present %v), want %v", envs[i]["project"], envs[i]["name"], got, ok, want)
		}
	}
	wantComponents := [][]any{
		{
			map[string]any{"name": "web-api", "state": "Paused", "reason": "PausedAtZero"},
			map[string]any{"name": "web-jobs", "state": "Paused"},
		},
		nil,
		{map[string]any{"name": "api-web", "state": "Ready", "reason": "AllComponentsCertified"}},
		nil,
	}
	for i, want := range wantComponents {
		got, ok := envs[i]["components"]
		if want == nil {
			if ok {
				t.Errorf("%v/%v carries components %v, want none", envs[i]["project"], envs[i]["name"], got)
			}
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%v/%v components = %v, want %v", envs[i]["project"], envs[i]["name"], got, want)
		}
	}
}

// A list that cannot read the pause fails rather than answer a paused environment as running.
func TestEnvs_List_FailsWhenThePauseCannotBeRead(t *testing.T) {
	mgr := &fakeEnvMgr{envs: []EnvironmentEntry{{Name: "production", Project: "web", Status: "active"}}}
	h := NewEnvironmentHandler(mgr).WithDeliveryHealth(fakeDeliveryHealth{err: errors.New("connection refused")})

	req := routestest.WithAuth(httptest.NewRequest(http.MethodGet, "/api/v1/environments", nil), routestest.DefaultUserContext())
	w := httptest.NewRecorder()
	h.List(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %s; want 500", w.Code, w.Body.String())
	}
}
