// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package loki

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/logs"
)

// Promtail writes a marker line's step into loop_runtime_step
// (infra/helm/promtail/values.yaml.gotmpl). The log of one step selects that label, and
// every line names its step from it (#1020): a selector on `step` matched nothing, and
// every line was named after its container, "main".
func TestBuildLogsOfOneStepSelectTheStepPromtailLabels(t *testing.T) {
	var asked string
	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("query")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{
			"resultType": "streams",
			"result": []any{map[string]any{
				"stream": map[string]string{"container": "main", "loop_runtime_step": "build-image-app", "loop_runtime_phase": "build"},
				"values": [][]string{{"1797800000000000000", `::loop-runtime:: phase=build step=build-image-app level=error msg="failed to push"`}},
			}},
		}})
	}))
	defer loki.Close()
	client := NewClient(loki.URL, loki.Client(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	entries, err := client.QueryBuildLogs(context.Background(), "build-7c348ee9ec6e832c", logs.LogQueryOpts{Step: "build-image-app"})

	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(asked, `loop_runtime_step="build-image-app"`) || strings.Contains(asked, ` step="`) {
		t.Errorf("query %s: want the step selected by loop_runtime_step", asked)
	}
	if len(entries) != 1 || entries[0].Step != "build-image-app" {
		t.Errorf("entries %+v: want one line of step build-image-app", entries)
	}
}
