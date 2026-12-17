// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/platformevents"
)

type keepEvents struct{ n int }

func (k *keepEvents) Append(context.Context, store.PlatformEvent) (bool, error) {
	k.n++
	return true, nil
}

func TestPlatformEventsRouteIsOffWithoutSources(t *testing.T) {
	if h := platformEventsRoute(config.Config{}, &keepEvents{}, reviewAs(loopdatabasesSA), slog.New(slog.NewTextHandler(io.Discard, nil))); h != nil {
		t.Fatal("the route is built with nobody allowed to post to it")
	}
}

// Only an account named in the sources gets past the authenticator, and only with its types.
func TestPlatformEventsRouteRecordsOnlyAnAllowedSourcesEvent(t *testing.T) {
	cfg := config.Config{PlatformEventSourcesJSON: `{"` + loopdatabasesSA + `":["database.read_only"]}`}
	body := `{"idempotency_key":"k1","event_type":"database.read_only","tenant_id":"tn-1","payload":{"event":"database.read_only"}}`
	for name, tc := range map[string]struct {
		caller string
		want   int
	}{
		"the source":      {loopdatabasesSA, http.StatusCreated},
		"another account": {"system:serviceaccount:default:default", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			events := &keepEvents{}
			h := platformEventsRoute(cfg, events, reviewAs(tc.caller), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if h == nil {
				t.Fatal("no handler with a source configured")
			}
			router := chi.NewRouter()
			router.Post(platformevents.Route, h.ServeHTTP)
			req := httptest.NewRequest(http.MethodPost, platformevents.Route, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer projected")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
			if (events.n == 1) != (tc.want == http.StatusCreated) {
				t.Errorf("recorded %d events", events.n)
			}
		})
	}
}
