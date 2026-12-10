// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package logshttp

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/logs/loki"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// fakeLokiLines serves query_range like Loki does: every stored line whose
// nanosecond timestamp is at or after the request's start.
type fakeLokiLines struct {
	mu    sync.Mutex
	lines [][2]string // [nanosecond timestamp, line]
}

func (f *fakeLokiLines) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	start, err := strconv.ParseInt(r.URL.Query().Get("start"), 10, 64)
	if err != nil {
		http.Error(w, "bad start", http.StatusBadRequest)
		return
	}
	values := "["
	for _, l := range f.lines {
		ns, _ := strconv.ParseInt(l[0], 10, 64)
		if ns < start {
			continue
		}
		if values != "[" {
			values += ","
		}
		values += fmt.Sprintf("[%q,%q]", l[0], l[1])
	}
	values += "]"
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"container":"app"},"values":%s}]}}`, values)
}

// Two lines an app logs in the same second must reach the client as two events
// with distinct, increasing ids, each sent once. The CLI drops an event whose id
// is not greater than the last one (getloopscale/loop-runtime#423), so ids cut to
// the second hid every line after the first of each second.
func TestStreamRuntimeLogsGivesLinesOfTheSameSecondDistinctIDsAndSendsEachOnce(t *testing.T) {
	// Arrange: a probe line, then the marked request about 220ms later in the
	// same second, both inside the ?since=10m window.
	second := time.Now().Add(-time.Minute).Truncate(time.Second).UnixNano()
	probe := strconv.FormatInt(second+284315000, 10)
	marked := strconv.FormatInt(second+501528416, 10)
	lokiServer := httptest.NewServer(&fakeLokiLines{lines: [][2]string{
		{probe, `{"path":"/health","marker":null}`},
		{marked, `{"path":"/health","marker":"mk-same-second"}`},
	}})
	defer lokiServer.Close()
	querier := loki.NewClient(lokiServer.URL, lokiServer.Client(), slog.Default())
	h := NewLogStreamHandler(&fakeStreamBuildStore{}, querier, LogStreamHandlerOpts{
		PollInterval: 10 * time.Millisecond,
		MaxDuration:  200 * time.Millisecond,
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/myapp/logs/stream?env=production&since=10m", nil)
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "myapp")
	w := httptest.NewRecorder()

	// Act
	h.StreamRuntimeLogs(w, req)

	// Assert
	var ids []string
	for _, ev := range parseSSEEvents(w.Body.String()) {
		if ev.eventType == "log" {
			ids = append(ids, ev.id)
		}
	}
	want := []string{probe, marked}
	if fmt.Sprint(ids) != fmt.Sprint(want) {
		t.Fatalf("log event ids = %v, want %v (each line once, id = its nanosecond timestamp)", ids, want)
	}
}
