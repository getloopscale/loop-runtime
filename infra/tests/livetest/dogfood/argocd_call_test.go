// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// applicationList is an Argo CD list answer of n Applications, each padded to about 4 KiB, as
// the managed fields and status of a real one make it.
func applicationList(n int) string {
	items := make([]string, 0, n)
	for i := range n {
		items = append(items, fmt.Sprintf(`{"metadata":{"name":"tn-%04d-app-production"},"status":{"padding":%q}}`,
			i, strings.Repeat("x", 4<<10)))
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

// The Applications of staging grow past 64 KiB within a day of validation rounds, and the
// argocd-sync journey decoded a body cut at exactly 65536 bytes (#1835).
func TestArgoCDCall_ReadsAListPastSixtyFourKiB(t *testing.T) {
	body := applicationList(40)
	if len(body) <= 64<<10 {
		t.Fatalf("the list is %d bytes; the test needs more than 64 KiB", len(body))
	}
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer argo.Close()

	answer, err := argoCDCall(context.Background(), argo.Client(), http.MethodGet, argo.URL+"/api/v1/applications", "token", "")
	if err != nil {
		t.Fatalf("argoCDCall: %v", err)
	}
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(answer.body), &list); err != nil {
		t.Fatalf("decode the %d bytes read of a %d byte list: %v", len(answer.body), len(body), err)
	}
	if len(list.Items) != 40 {
		t.Fatalf("read %d Applications, want 40", len(list.Items))
	}
}

// A body past the bound is an error that names the bound, never a body cut short that fails
// later as a JSON syntax error.
func TestArgoCDCall_RefusesABodyPastItsBound(t *testing.T) {
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat(" ", argoCDMaxBody+1)))
	}))
	defer argo.Close()

	_, err := argoCDCall(context.Background(), argo.Client(), http.MethodGet, argo.URL+"/api/v1/applications", "token", "")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprint(argoCDMaxBody)) {
		t.Fatalf("argoCDCall of a body past %d bytes = %v; want an error naming the bound", argoCDMaxBody, err)
	}
}
