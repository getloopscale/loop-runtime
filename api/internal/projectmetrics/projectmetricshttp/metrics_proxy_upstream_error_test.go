// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projectmetricshttp_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projectmetrics/projectmetricshttp"
)

// A metrics query that fails upstream is logged with why, and the answer says whether
// Prometheus could not be reached or answered something that is not a query result.
// Before this, every failure answered the same 502 and logged nothing, so a Prometheus
// agent that refuses queries (#919) looked the same as a store that was down.

func serveMetrics(t *testing.T, prometheusURL string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var logs bytes.Buffer
	handler := projectmetricshttp.NewMetricsProxyHandler(
		&fakeProjectStore{project: &ports.ProjectResult{Name: "shop"}},
		projectmetricshttp.NewPrometheusClient(prometheusURL, nil),
	).WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	rec := httptest.NewRecorder()
	handler.Get(rec, newMetricsRequest("shop", "signal=replicas_ready&range=1h", true))
	return rec, logs.String()
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return body["error"]
}

func TestMetricsProxyLogsWhyPrometheusRefusedTheQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		// The answer echoes the query, as Prometheus parse errors do.
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status": "error", "errorType": "unavailable",
			"error": "unavailable with Prometheus Agent: " + r.URL.Query().Get("query"),
		})
	}))
	defer srv.Close()

	rec, logs := serveMetrics(t, srv.URL)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if got := errorCode(t, rec); got != "prometheus_invalid_response" {
		t.Errorf("error = %q, want prometheus_invalid_response", got)
	}
	for _, want := range []string{"level=WARN", "status=422", "unavailable with Prometheus Agent", "signal=replicas_ready"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log does not say %q:\n%s", want, logs)
		}
	}
	for _, leak := range []string{"loop_runtime_app:kube_pod_status_ready:sum", `\"acme\"`, `\"shop\"`} {
		if strings.Contains(logs, leak) {
			t.Errorf("the log carries the query (%s):\n%s", leak, logs)
		}
	}
}

func TestMetricsProxyLogsThatPrometheusIsUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	closed := srv.URL
	srv.Close()

	rec, logs := serveMetrics(t, closed)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if got := errorCode(t, rec); got != "prometheus_unreachable" {
		t.Errorf("error = %q, want prometheus_unreachable", got)
	}
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "connection refused") {
		t.Errorf("the log does not say Prometheus refused the connection:\n%s", logs)
	}
	if strings.Contains(logs, "query=") || strings.Contains(logs, url.QueryEscape("loop_runtime_app:")) {
		t.Errorf("the log carries the query URL:\n%s", logs)
	}
}
