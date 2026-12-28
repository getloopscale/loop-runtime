// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformevents

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
)

const loopdatabases = "system:serviceaccount:loop-runtime-data-plane:loopdatabases"

// fakeStore keeps what the handler appended and answers as the real store does: a second
// event with the same source and key is a duplicate, and an unknown tenant is ErrUnknownTenant.
type fakeStore struct {
	appended []store.PlatformEvent
	tenants  map[string]bool
	err      error
}

func (f *fakeStore) Append(_ context.Context, ev store.PlatformEvent) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	if !f.tenants[ev.TenantID] {
		return false, store.ErrUnknownTenant
	}
	for _, seen := range f.appended {
		if seen.Source == ev.Source && seen.IdempotencyKey == ev.IdempotencyKey {
			return false, nil
		}
	}
	f.appended = append(f.appended, ev)
	return true, nil
}

// admitted is what workloadauth.Require leaves in the context for a reviewed token.
type admitted struct{ username string }

func (a admitted) Review(context.Context, string, string) (workloadauth.Identity, error) {
	return workloadauth.Identity{Username: a.username}, nil
}

func serve(t *testing.T, s *fakeStore, caller, body string) *httptest.ResponseRecorder {
	t.Helper()
	sources := Sources{loopdatabases: {"database.size_warning", "database.read_only", "database.blocked"}}
	h := workloadauth.Require(admitted{caller}, []string{loopdatabases, "system:serviceaccount:loop-runtime-system:other"},
		slog.New(slog.NewTextHandler(io.Discard, nil)))(NewHandler(s, sources, slog.New(slog.NewTextHandler(io.Discard, nil))))
	req := httptest.NewRequest(http.MethodPost, Route, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func newStore() *fakeStore { return &fakeStore{tenants: map[string]bool{"tn-1": true}} }

const readOnly = `{"idempotency_key":"db-1:read_only:2026-12-17","event_type":"database.read_only","tenant_id":"tn-1",` +
	`"correlation_id":"corr-1","payload":{"event":"database.read_only","database":"db-1"}}`

func TestAppendsAnEventOfATypeItsSourceMaySend(t *testing.T) {
	s := newStore()
	rec := serve(t, s, loopdatabases, readOnly)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", rec.Code, rec.Body)
	}
	if len(s.appended) != 1 {
		t.Fatalf("appended %d events, want 1", len(s.appended))
	}
	got := s.appended[0]
	if got.Source != loopdatabases || got.IdempotencyKey != "db-1:read_only:2026-12-17" || got.EventType != "database.read_only" ||
		got.TenantID != "tn-1" || got.CorrelationID != "corr-1" {
		t.Errorf("appended %+v", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(got.Payload, &payload); err != nil || payload["database"] != "db-1" {
		t.Errorf("payload = %s (%v), want the one posted", got.Payload, err)
	}
	var answer struct {
		Created bool `json:"created"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || !answer.Created {
		t.Errorf("answer = %s, want created true", rec.Body)
	}
}

// The same episode posted twice, after a timeout or a restart, is one event.
func TestAnswersADuplicateWithoutAppendingItAgain(t *testing.T) {
	s := newStore()
	serve(t, s, loopdatabases, readOnly)
	rec := serve(t, s, loopdatabases, readOnly)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"created":false`) {
		t.Fatalf("second post = %d %s, want 200 with created false", rec.Code, rec.Body)
	}
	if len(s.appended) != 1 {
		t.Fatalf("appended %d events, want 1", len(s.appended))
	}
}

func TestRefusesATypeTheSourceMayNotSend(t *testing.T) {
	for name, tc := range map[string]struct{ caller, body string }{
		"another service's type":          {loopdatabases, strings.Replace(readOnly, `database.read_only","tenant_id`, `deploy.succeeded","tenant_id`, 1)},
		"an allowed caller with no types": {"system:serviceaccount:loop-runtime-system:other", readOnly},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore()
			rec := serve(t, s, tc.caller, tc.body)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "event_type_not_allowed") {
				t.Fatalf("status = %d %s, want 403 event_type_not_allowed", rec.Code, rec.Body)
			}
			if len(s.appended) != 0 {
				t.Fatal("appended a refused event")
			}
		})
	}
}

func TestRefusesAMalformedEvent(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":                         `{"idempotency_key":`,
		"an unknown field":                 strings.Replace(readOnly, `"tenant_id"`, `"tenant":"x","tenant_id"`, 1),
		"no idempotency key":               strings.Replace(readOnly, `"db-1:read_only:2026-12-17"`, `""`, 1),
		"a key with a space":               strings.Replace(readOnly, `db-1:read_only:2026-12-17`, `db 1`, 1),
		"a key over 200 characters":        strings.Replace(readOnly, `db-1:read_only:2026-12-17`, strings.Repeat("k", 201), 1),
		"no tenant":                        strings.Replace(readOnly, `"tenant_id":"tn-1"`, `"tenant_id":""`, 1),
		"a payload that is not an object":  strings.Replace(readOnly, `{"event":"database.read_only","database":"db-1"}`, `["db-1"]`, 1),
		"a payload naming another event":   strings.Replace(readOnly, `"event":"database.read_only"`, `"event":"database.blocked"`, 1),
		"a payload without its event name": strings.Replace(readOnly, `"event":"database.read_only",`, ``, 1),
		"a payload that names its own id":  strings.Replace(readOnly, `"event":"database.read_only",`, `"event":"database.read_only","event_id":"7",`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore()
			rec := serve(t, s, loopdatabases, body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d %s, want 400", rec.Code, rec.Body)
			}
			if len(s.appended) != 0 {
				t.Fatal("appended a malformed event")
			}
		})
	}
}

func TestRefusesAnEventLargerThanTheCap(t *testing.T) {
	s := newStore()
	big := strings.Replace(readOnly, `"database":"db-1"`, `"database":"`+strings.Repeat("x", MaxEventBytes)+`"`, 1)
	if rec := serve(t, s, loopdatabases, big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}

func TestNamesATenantThatDoesNotExist(t *testing.T) {
	s := newStore()
	rec := serve(t, s, loopdatabases, strings.Replace(readOnly, `"tenant_id":"tn-1"`, `"tenant_id":"tn-gone"`, 1))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "tenant_not_found") {
		t.Fatalf("status = %d %s, want 404 tenant_not_found", rec.Code, rec.Body)
	}
}

// A store that failed may have recorded nothing: the service keeps the event and posts again.
func TestAnswers503WhenTheStoreFails(t *testing.T) {
	s := newStore()
	s.err = errors.New("connection reset")
	if rec := serve(t, s, loopdatabases, readOnly); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

// The handler is only ever mounted behind workloadauth.Require; reached without an identity it
// refuses rather than record an event with no source.
func TestRefusesARequestWithoutAnIdentity(t *testing.T) {
	s := newStore()
	h := NewHandler(s, Sources{loopdatabases: {"database.read_only"}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, Route, strings.NewReader(readOnly)))
	if rec.Code != http.StatusInternalServerError || len(s.appended) != 0 {
		t.Fatalf("status = %d, appended %d; want 500 and nothing", rec.Code, len(s.appended))
	}
}
