// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projectmetricshttp_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"net/http/httptest"

	"github.com/getloopscale/loop-runtime/api/internal/projectmetrics/projectmetricshttp"
)

// A project lookup that fails is logged with why, and a request its client abandoned is not
// answered as a server failure, which would burn the availability budget (#1833).

func serveLookupFailure(t *testing.T, lookupErr error, cancelled bool) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var logs bytes.Buffer
	handler := projectmetricshttp.NewMetricsProxyHandler(
		&fakeProjectStore{err: lookupErr}, &fakePrometheusQueryClient{},
	).WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	req := newMetricsRequest("shop", "signal=uptime_24h&range=7d", true)
	req.Header.Set("Correlation-ID", "cid-1833")
	if cancelled {
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	handler.Get(rec, req)
	return rec, logs.String()
}

func TestMetricsProxyLogsWhyTheProjectLookupFailed(t *testing.T) {
	rec, logs := serveLookupFailure(t, errors.New("conn reset by peer"), false)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	for _, want := range []string{"level=ERROR", "project=shop", "conn reset by peer", "correlation_id=cid-1833"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log does not say %q:\n%s", want, logs)
		}
	}
}

func TestMetricsProxyAnswersAnAbandonedRequestAsClientClosed(t *testing.T) {
	rec, logs := serveLookupFailure(t, context.Canceled, true)

	if rec.Code != 499 {
		t.Errorf("status = %d, want 499 (client closed request), not a server failure", rec.Code)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("an abandoned request is logged as an error:\n%s", logs)
	}
}
