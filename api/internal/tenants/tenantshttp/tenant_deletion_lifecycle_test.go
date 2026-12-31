// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantshttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/tenants/tenantshttp"
)

func owner(tenantID string) *auth.UserContext {
	return &auth.UserContext{UserID: "user-1", Email: "owner@example.com", TenantID: tenantID, Role: "owner"}
}

func serve(t *testing.T, h http.Handler, method, path string, uc *auth.UserContext) *httptest.ResponseRecorder {
	t.Helper()
	req := withUserContext(httptest.NewRequest(method, path, nil), uc)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// The grace period is the platform's, so staging can run the customer's path in minutes.
func TestTheDeletionGracePeriodIsTheConfiguredOne(t *testing.T) {
	store := newFakeDeletionStore()
	h := tenantshttp.NewTenantHandler(store, slog.Default(), func(string) bool { return false }, 7*time.Minute).WithScheduler(&fakeScheduler{store: store})
	r := chi.NewRouter()
	r.Delete("/api/v1/tenants/{id}", h.Delete)

	before := time.Now()
	rec := serve(t, r, http.MethodDelete, "/api/v1/tenants/tn-grace", owner("tn-grace"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	var resp tenantshttp.TenantDeletionResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.GraceUntil == nil {
		t.Fatal("no grace_until")
	}
	if got := resp.GraceUntil.Sub(before); got < 7*time.Minute || got > 7*time.Minute+time.Minute {
		t.Fatalf("grace_until is %v after the request, want 7 minutes", got)
	}
	if !strings.Contains(resp.Message, resp.GraceUntil.UTC().Format(time.RFC3339)) {
		t.Fatalf("the message %q does not say until when the team can be restored", resp.Message)
	}
}

func TestATeamConfiguredWithoutAGracePeriodIsRefusedAtStartup(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a zero grace period was accepted")
		}
	}()
	tenantshttp.NewTenantHandler(newFakeDeletionStore(), slog.Default(), func(string) bool { return false }, 0)
}

// A worker that took the deletion makes it final, even with time left on the grace period.
func TestARestoreAfterTheWorkerTookTheDeletionIsRefused(t *testing.T) {
	store := newFakeDeletionStore()
	grace := time.Now().Add(time.Hour)
	store.records["tn-taken"] = &tenantshttp.DeletionRecord{TenantID: "tn-taken", GraceUntil: &grace, State: ports.TenantDeletionDeleting}

	rec := serve(t, setupTenantRouter(store), http.MethodPost, "/api/v1/tenants/tn-taken/restore", owner("tn-taken"))
	if rec.Code != http.StatusGone {
		t.Fatalf("restore of a deletion in progress: %d %s, want 410", rec.Code, rec.Body.String())
	}
	if store.records["tn-taken"] == nil {
		t.Fatal("the deletion in progress was cancelled")
	}
}

func TestTheDeletionStatusFollowsTheDeletionToItsEnd(t *testing.T) {
	store := newFakeDeletionStore()
	r := setupTenantRouter(store)
	grace := time.Now().Add(time.Hour)
	store.records["tn-s"] = &tenantshttp.DeletionRecord{TenantID: "tn-s", RequestedAt: time.Now(), GraceUntil: &grace, State: ports.TenantDeletionPending}
	store.projects["tn-s"] = 2

	read := func() tenantshttp.TenantDeletionStatus {
		t.Helper()
		rec := serve(t, r, http.MethodGet, "/api/v1/tenants/tn-s/deletion", owner("tn-s"))
		if rec.Code != http.StatusOK {
			t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
		}
		var s tenantshttp.TenantDeletionStatus
		if err := json.NewDecoder(rec.Body).Decode(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := read(); s.Status != tenantshttp.DeletionStatusPending || s.ProjectsRemaining != 2 || s.GraceUntil == nil {
		t.Fatalf("in the grace period: %+v", s)
	}
	store.records["tn-s"].State = ports.TenantDeletionDeleting
	store.projects["tn-s"] = 1
	if s := read(); s.Status != tenantshttp.DeletionStatusDeleting || s.ProjectsRemaining != 1 {
		t.Fatalf("while deleting: %+v", s)
	}
	delete(store.records, "tn-s")
	store.tombstones["tn-s"] = &ports.TenantTombstone{TenantID: "tn-s", DeletedAt: time.Now()}
	if s := read(); s.Status != tenantshttp.DeletionStatusDeleted || s.CompletedAt == nil {
		t.Fatalf("after the purge: %+v", s)
	}
}

func TestATeamWithNoDeletionHasNoDeletionStatus(t *testing.T) {
	rec := serve(t, setupTenantRouter(newFakeDeletionStore()), http.MethodGet, "/api/v1/tenants/tn-none/deletion", owner("tn-none"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("%d %s, want 404", rec.Code, rec.Body.String())
	}
}

func TestTheDeletionStatusOfAnotherTeamIsForbidden(t *testing.T) {
	rec := serve(t, setupTenantRouter(newFakeDeletionStore()), http.MethodGet, "/api/v1/tenants/tn-other/deletion", owner("tn-mine"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("%d %s, want 403", rec.Code, rec.Body.String())
	}
}

func gated(store tenantshttp.TenantDeletionStore) http.Handler {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
	tenantFrom := func(r *http.Request) string {
		if uc := auth.GetUserContext(r.Context()); uc != nil {
			return uc.TenantID
		}
		return ""
	}
	return tenantshttp.RequireNotBeingDeleted(store, tenantFrom, slog.Default())(ok)
}

// Once a worker took the deletion, nothing new may be created or deployed: it would outlive
// the purge or keep the worker waiting for it.
func TestCreatingOrDeployingInATeamBeingDeletedIsRefused(t *testing.T) {
	store := newFakeDeletionStore()
	store.records["tn-going"] = &tenantshttp.DeletionRecord{TenantID: "tn-going", State: ports.TenantDeletionDeleting}

	rec := serve(t, gated(store), http.MethodPost, "/api/v1/projects", owner("tn-going"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("%d %s, want 409", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != tenantshttp.TenantBeingDeletedCode || !strings.Contains(body["message"].(string), "/api/v1/tenants/tn-going/deletion") {
		t.Fatalf("refusal %v: want TENANT_BEING_DELETED and where to follow the deletion", body)
	}
}

func TestATeamInItsGracePeriodStillWorks(t *testing.T) {
	store := newFakeDeletionStore()
	grace := time.Now().Add(time.Hour)
	store.records["tn-grace"] = &tenantshttp.DeletionRecord{TenantID: "tn-grace", GraceUntil: &grace, State: ports.TenantDeletionPending}
	for _, id := range []string{"tn-grace", "tn-live"} {
		if rec := serve(t, gated(store), http.MethodPost, "/api/v1/projects", owner(id)); rec.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s, want the request through", id, rec.Code, rec.Body.String())
		}
	}
}

type unreadableDeletions struct{ *fakeTenantDeletionStore }

func (unreadableDeletions) GetPendingDeletion(_ context.Context, _ string) (*tenantshttp.DeletionRecord, error) {
	return nil, errors.New("database is down")
}

func TestTheBeingDeletedGateFailsClosed(t *testing.T) {
	rec := serve(t, gated(unreadableDeletions{newFakeDeletionStore()}), http.MethodPost, "/api/v1/projects", owner("tn-x"))
	if rec.Code == http.StatusCreated {
		t.Fatal("the request went through while the deletion state could not be read")
	}
}
