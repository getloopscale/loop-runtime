// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argocd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// SyncAppliedSince reads the Application's last operation: a sync applied since a time is
// one that started then or later and succeeded (#962).
func TestSyncAppliedSince(t *testing.T) {
	since := time.Date(2026, 12, 19, 22, 40, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, operation string
		applied, failed bool
		// pending is the Application's operation field: the sync the API server has
		// accepted and the controller has not finished. Empty means none.
		pending string
	}{
		{"no operation yet", `{}`, false, false, ""},
		{"an earlier sync that succeeded", `{"phase":"Succeeded","startedAt":"2026-12-19T22:35:00Z"}`, false, false, ""},
		{"its sync still running", `{"phase":"Running","startedAt":"2026-12-19T22:40:03Z"}`, false, false, ""},
		{"its sync succeeded", `{"phase":"Succeeded","startedAt":"2026-12-19T22:40:03Z"}`, true, false, ""},
		{"a second of clock skew between the API and Argo CD", `{"phase":"Succeeded","startedAt":"2026-12-19T22:39:59Z"}`, true, false, ""},
		{"its sync failed", `{"phase":"Failed","startedAt":"2026-12-19T22:40:03Z","message":"one or more objects failed to apply"}`, false, true, ""},
		{"an earlier sync that failed", `{"phase":"Failed","startedAt":"2026-12-19T22:30:00Z"}`, false, false, ""},
		// The sync before it ended a second before the request, inside the clock skew, and
		// the requested one is still queued: the state on the Application is the old one.
		// Read a second after the request, that is not the requested sync applied (#1352).
		{"the sync before it, while its own is queued", `{"phase":"Succeeded","startedAt":"2026-12-19T22:39:59Z"}`,
			false, false, `{"sync":{"prune":true}}`},
		{"the sync before it failed, while its own is queued", `{"phase":"Failed","startedAt":"2026-12-19T22:39:59Z"}`,
			false, false, `{"sync":{"prune":true}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/applications/tn-1-app-production" {
					t.Errorf("%s %s", r.Method, r.URL.Path)
				}
				pending := ""
				if tc.pending != "" {
					pending = `"operation":` + tc.pending + `,`
				}
				fmt.Fprintf(w, `{%s"status":{"operationState":%s}}`, pending, tc.operation)
			}))
			defer srv.Close()

			applied, err := newHTTPTestSyncClient(t, srv.URL).SyncAppliedSince(context.Background(), "tn-1-app-production", since)
			if applied != tc.applied || (err != nil) != tc.failed {
				t.Errorf("applied %v, err %v; want applied %v, failed %v", applied, err, tc.applied, tc.failed)
			}
		})
	}
}
