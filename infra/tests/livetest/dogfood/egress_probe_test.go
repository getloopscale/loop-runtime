// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProbeDial_AsksTheAppAndReadsItsAnswer(t *testing.T) {
	var query string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		if r.URL.Path != "/dial" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"connected":false,"error":"ETIMEDOUT","ms":5003}`))
	}))
	defer app.Close()

	answer, err := ProbeDial(context.Background(), app.Client(), app.URL+"/", "smtp.example.com", 587, true)

	if err != nil {
		t.Fatalf("ProbeDial: %v", err)
	}
	if !answer.TimedOut() || answer.Connected {
		t.Errorf("answer = %+v, want a timed out connection", answer)
	}
	if query != "host=smtp.example.com&port=587&tls=1" {
		t.Errorf("query = %q", query)
	}
}

func TestProbeDial_FailsOnAnAppThatDoesNotKnowTheRoute(t *testing.T) {
	app := httptest.NewServer(http.NotFoundHandler())
	defer app.Close()

	if _, err := ProbeDial(context.Background(), app.Client(), app.URL, "example.com", 443, false); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("ProbeDial error = %v, want one naming HTTP 404", err)
	}
}

func TestDialAnswer_TimedOutIsOnlyADroppedConnection(t *testing.T) {
	refused, timedOut := "ECONNREFUSED", "ETIMEDOUT"
	cases := []struct {
		answer DialAnswer
		want   bool
	}{
		{DialAnswer{Connected: false, Error: &timedOut}, true},
		{DialAnswer{Connected: false, Error: &refused}, false},
		{DialAnswer{Connected: true}, false},
		{DialAnswer{Connected: false}, false},
	}
	for _, c := range cases {
		if got := c.answer.TimedOut(); got != c.want {
			t.Errorf("%v.TimedOut() = %v, want %v", c.answer, got, c.want)
		}
	}
}

func TestSplitHostPort(t *testing.T) {
	host, port, err := SplitHostPort("db.staging.getloopscale.app:5432")
	if err != nil || host != "db.staging.getloopscale.app" || port != 5432 {
		t.Fatalf("SplitHostPort = %q, %d, %v", host, port, err)
	}
	for _, bad := range []string{"", "db.example.com", "db.example.com:0", "db.example.com:x"} {
		if _, _, err := SplitHostPort(bad); err == nil {
			t.Errorf("SplitHostPort(%q) accepted it", bad)
		}
	}
}

func TestClusterNodeAddress_ReadsTheFirstNodesInternalAddress(t *testing.T) {
	var args string
	kubectl := func(_ context.Context, a ...string) (string, error) {
		args = strings.Join(a, " ")
		return "10.40.128.4", nil
	}
	got, err := ClusterNodeAddress(context.Background(), kubectl, "core")
	if err != nil || got != "10.40.128.4" {
		t.Fatalf("ClusterNodeAddress = %q, %v", got, err)
	}
	if !strings.HasPrefix(args, "--context core get nodes") {
		t.Errorf("kubectl ran with %q", args)
	}
	empty := func(context.Context, ...string) (string, error) { return "", nil }
	if _, err := ClusterNodeAddress(context.Background(), empty, "core"); err == nil {
		t.Error("an empty answer was taken as an address")
	}
}

func TestServiceNodePort_ReadsThePublishedPort(t *testing.T) {
	kubectl := func(_ context.Context, a ...string) (string, error) {
		if !strings.Contains(strings.Join(a, " "), "jsonpath={.spec.ports[?(@.port==5432)].nodePort}") {
			t.Errorf("kubectl ran with %v", a)
		}
		return "30543", nil
	}
	got, err := ServiceNodePort(context.Background(), kubectl, "core", "traefik", "traefik", 5432)
	if err != nil || got != 30543 {
		t.Fatalf("ServiceNodePort = %d, %v", got, err)
	}
	none := func(context.Context, ...string) (string, error) { return "", nil }
	if _, err := ServiceNodePort(context.Background(), none, "core", "traefik", "traefik", 5432); err == nil {
		t.Error("a Service without the port was taken as one")
	}
}
