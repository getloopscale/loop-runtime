// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package pausedpage_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/pausedpage"
)

// Every request to a paused app, whatever its method, path or body, gets 503 with the paused
// state, a retry hint and no caching, so a client and a cache in between can tell a pause from
// an outage and neither keeps the answer once the app is resumed.
func TestEveryRequestToAPausedAppGetsThePausedAnswer(t *testing.T) {
	srv := httptest.NewServer(pausedpage.Handler())
	defer srv.Close()
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/", ""},
		{http.MethodGet, "/api/v1/things?page=2", ""},
		{http.MethodPost, "/webhook", `{"event":"push"}`},
		{http.MethodHead, "/", ""},
		{http.MethodOptions, "/", ""},
		{http.MethodGet, "/health", ""},
	} {
		req, err := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		for header, want := range map[string]string{
			pausedpage.StateHeader: "paused",
			"Retry-After":          "60",
			"Cache-Control":        "no-store",
		} {
			if got := resp.Header.Get(header); got != want {
				t.Errorf("%s %s: %s %q, want %q", c.method, c.path, header, got, want)
			}
		}
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status %d, want 503", c.method, c.path, resp.StatusCode)
		}
		if c.method != http.MethodHead && !strings.Contains(string(body), "paused") {
			t.Errorf("%s %s: body %q does not say the app is paused", c.method, c.path, body)
		}
	}
}
