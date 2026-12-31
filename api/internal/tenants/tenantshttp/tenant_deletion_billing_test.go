// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantshttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/tenants/tenantshttp"
)

// fakeScheduler refuses as the last team of a live subscription when last is set, fails with
// err, and otherwise records the request in store.
type fakeScheduler struct {
	store tenantshttp.TenantDeletionStore
	last  bool
	err   error
	asked []string
}

func (s *fakeScheduler) ScheduleDeletion(ctx context.Context, req tenantshttp.DeletionRequest) (*tenantshttp.DeletionRecord, error) {
	s.asked = append(s.asked, req.TenantID)
	switch {
	case s.err != nil:
		return nil, s.err
	case s.last:
		return nil, fmt.Errorf("scheduler: %w", ports.ErrLastTeamOfLiveSubscription)
	}
	return s.store.RequestDeletion(ctx, req)
}

func billingRouter(store tenantshttp.TenantDeletionStore, scheduler ports.TenantDeletionScheduler) *chi.Mux {
	h := tenantshttp.NewTenantHandler(store, slog.Default(), func(string) bool { return false }, 24*time.Hour)
	if scheduler != nil {
		h = h.WithScheduler(scheduler)
	}
	r := chi.NewRouter()
	r.Delete("/api/v1/tenants/{id}", h.Delete)
	r.Get("/api/v1/tenants/{id}/deletion", h.Deletion)
	return r
}

// Deleting the last team of an Account whose Stripe subscription still bills is refused before
// the grace period starts (#2002): the purge could not remove the team without dropping the
// record of a subscription that keeps charging, and the owner would learn it only after the
// team's apps were gone. The refusal says how to cancel, and nothing is scheduled.
func TestDeletingTheLastTeamOfALiveSubscriptionIsRefusedWithWhatToDo(t *testing.T) {
	store := newFakeDeletionStore()
	rec := serve(t, billingRouter(store, &fakeScheduler{store: store, last: true}), http.MethodDelete, "/api/v1/tenants/tn-paying", owner("tn-paying"))

	if rec.Code != http.StatusConflict {
		t.Fatalf("delete of the last paying team: %d %s, want 409", rec.Code, rec.Body.String())
	}
	var body struct {
		Code     string `json:"code"`
		Message  string `json:"message"`
		TenantID string `json:"tenant_id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Code != tenantshttp.LastTeamHasLiveSubscriptionCode || body.TenantID != "tn-paying" {
		t.Fatalf("refusal = %+v, want code %s for tn-paying", body, tenantshttp.LastTeamHasLiveSubscriptionCode)
	}
	for _, want := range []string{"Settings > Billing", "cancel"} {
		if !strings.Contains(body.Message, want) {
			t.Errorf("the message %q does not say %q", body.Message, want)
		}
	}
	if len(store.records) != 0 {
		t.Fatalf("a refused deletion was scheduled: %v", store.records)
	}
}

// A team whose Account keeps another team, or has no subscription Stripe still bills, is
// deleted as before.
func TestATeamThatIsNotTheLastOfALiveSubscriptionIsScheduled(t *testing.T) {
	store := newFakeDeletionStore()
	guard := &fakeScheduler{store: store}
	rec := serve(t, billingRouter(store, guard), http.MethodDelete, "/api/v1/tenants/tn-free", owner("tn-free"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s, want 202", rec.Code, rec.Body.String())
	}
	if len(guard.asked) != 1 || guard.asked[0] != "tn-free" {
		t.Fatalf("the guard was asked about %v, want tn-free", guard.asked)
	}
}

// The check fails closed: without an answer from the scheduler, or without one at all, nothing
// is scheduled.
func TestADeletionWhoseBillingCannotBeReadIsNotScheduled(t *testing.T) {
	for name, failing := range map[string]bool{"scheduler error": true, "no scheduler": false} {
		store := newFakeDeletionStore()
		var scheduler ports.TenantDeletionScheduler
		if failing {
			scheduler = &fakeScheduler{store: store, err: errors.New("connection refused")}
		}
		rec := serve(t, billingRouter(store, scheduler), http.MethodDelete, "/api/v1/tenants/tn-x", owner("tn-x"))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: delete answered %d %s, want 503", name, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "connection refused") {
			t.Errorf("%s: the answer shows the internal error: %s", name, rec.Body.String())
		}
		if len(store.records) != 0 {
			t.Errorf("%s: scheduled %v", name, store.records)
		}
	}
}

// GET /deletion shows what the last attempt stopped at: an error the owner may have to act on,
// or what the deletion waits for (#2002).
func TestTheDeletionShowsWhatItsLastAttemptStoppedAt(t *testing.T) {
	at := time.Date(2026, 12, 31, 5, 0, 0, 0, time.UTC)
	for _, blocker := range []ports.TenantDeletionBlocker{
		{Kind: ports.TenantDeletionFailed, Code: ports.DeletionBlockedLiveSubscription, Message: "cancel the subscription", At: at},
		{Kind: ports.TenantDeletionWaiting, Code: ports.DeletionBlockedUnreportedUsage, Message: "waiting for the usage report", At: at},
	} {
		store := newFakeDeletionStore()
		b := blocker
		store.records["tn-b"] = &tenantshttp.DeletionRecord{TenantID: "tn-b", State: ports.TenantDeletionDeleting, Blocker: &b}
		rec := serve(t, billingRouter(store, &fakeScheduler{store: store}), http.MethodGet, "/api/v1/tenants/tn-b/deletion", owner("tn-b"))
		if rec.Code != http.StatusOK {
			t.Fatalf("deletion: %d %s", rec.Code, rec.Body.String())
		}
		var got struct {
			LastError  *ports.TenantDeletionBlocker `json:"last_error"`
			WaitingFor *ports.TenantDeletionBlocker `json:"waiting_for"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		shown, other := got.LastError, got.WaitingFor
		if blocker.Kind == ports.TenantDeletionWaiting {
			shown, other = got.WaitingFor, got.LastError
		}
		if shown == nil || other != nil || shown.Code != blocker.Code || shown.Message != blocker.Message || !shown.At.Equal(at) {
			t.Fatalf("%s: last_error %+v, waiting_for %+v; want only %+v", blocker.Kind, got.LastError, got.WaitingFor, blocker)
		}
	}
}
