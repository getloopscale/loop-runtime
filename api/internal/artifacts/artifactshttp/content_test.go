// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifactshttp

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// contentPath is the path of the content URL the view hands out.
func (h *harness) contentPath(t *testing.T, as *user, id string) string {
	t.Helper()
	code, v := h.view(t, as, id)
	if code != http.StatusOK {
		t.Fatalf("view: status %d", code)
	}
	u, err := url.Parse(v.ContentURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Path
}

func (h *harness) fetch(t *testing.T, host, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "https://"+host+path, nil)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

func TestContentHostServesThePageAndTheFilesItReads(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "<h1>Q4</h1>"}, file{"data/sales.csv", "a,b"})
	base := h.contentPath(t, &ana, r.ID)

	page := h.fetch(t, testContentHost, base)
	if page.Code != http.StatusOK || page.Body.String() != "<h1>Q4</h1>" {
		t.Fatalf("index: status %d, body %q", page.Code, page.Body)
	}
	if got := page.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("index Content-Type = %q", got)
	}
	data := h.fetch(t, testContentHost, base+"data/sales.csv")
	if data.Code != http.StatusOK || data.Body.String() != "a,b" || data.Header().Get("Content-Type") != "text/csv; charset=utf-8" {
		t.Errorf("data file: status %d, type %q, body %q", data.Code, data.Header().Get("Content-Type"), data.Body)
	}
}

func TestContentRunsSandboxedAndOnlyInsideTheConsole(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})
	rec := h.fetch(t, testContentHost, h.contentPath(t, &ana, r.ID))

	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"sandbox allow-scripts", "frame-ancestors " + testConsole, "connect-src 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("Content-Security-Policy %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "allow-same-origin") {
		t.Errorf("Content-Security-Policy %q lets the page keep its origin", csp)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "" {
		t.Errorf("X-Frame-Options = %q; it would keep the console from framing the artifact", got)
	}
	for header, want := range map[string]string{
		"X-Content-Type-Options":       "nosniff",
		"X-Robots-Tag":                 "noindex, nofollow",
		"Referrer-Policy":              "no-referrer",
		"Access-Control-Allow-Origin":  "*",
		"Cross-Origin-Resource-Policy": "cross-origin",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestContentRefusesWhatTheTokenDoesNotGrant(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})
	base := h.contentPath(t, &ana, r.ID)

	cases := map[string]struct{ host, path string }{
		"the API host":               {"api.staging.getloopscale.com", base},
		"a forged token":             {testContentHost, "/c/forged.token/"},
		"a missing file":             {testContentHost, base + "nope.js"},
		"a path out of the artifact": {testContentHost, base + "../index.html"},
		"an encoded traversal":       {testContentHost, base + "%2e%2e/index.html"},
	}
	for name, c := range cases {
		if rec := h.fetch(t, c.host, c.path); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", name, rec.Code)
		}
	}
}

func TestContentTokenStopsWorkingWhenItExpires(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})
	base := h.contentPath(t, &ana, r.ID)

	h.content.now = func() time.Time { return testNow.Add(ContentTokenTTL + time.Second) }
	if rec := h.fetch(t, testContentHost, base); rec.Code != http.StatusNotFound {
		t.Errorf("expired token: status %d, want 404", rec.Code)
	}
}
