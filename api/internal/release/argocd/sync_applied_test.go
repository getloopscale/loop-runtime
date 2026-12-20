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
	}{
		{"no operation yet", `{}`, false, false},
		{"an earlier sync that succeeded", `{"phase":"Succeeded","startedAt":"2026-12-19T22:35:00Z"}`, false, false},
		{"its sync still running", `{"phase":"Running","startedAt":"2026-12-19T22:40:03Z"}`, false, false},
		{"its sync succeeded", `{"phase":"Succeeded","startedAt":"2026-12-19T22:40:03Z"}`, true, false},
		{"a second of clock skew between the API and Argo CD", `{"phase":"Succeeded","startedAt":"2026-12-19T22:39:59Z"}`, true, false},
		{"its sync failed", `{"phase":"Failed","startedAt":"2026-12-19T22:40:03Z","message":"one or more objects failed to apply"}`, false, true},
		{"an earlier sync that failed", `{"phase":"Failed","startedAt":"2026-12-19T22:30:00Z"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/applications/tn-1-app-production" {
					t.Errorf("%s %s", r.Method, r.URL.Path)
				}
				fmt.Fprintf(w, `{"status":{"operationState":%s}}`, tc.operation)
			}))
			defer srv.Close()

			applied, err := newHTTPTestSyncClient(t, srv.URL).SyncAppliedSince(context.Background(), "tn-1-app-production", since)
			if applied != tc.applied || (err != nil) != tc.failed {
				t.Errorf("applied %v, err %v; want applied %v, failed %v", applied, err, tc.applied, tc.failed)
			}
		})
	}
}
