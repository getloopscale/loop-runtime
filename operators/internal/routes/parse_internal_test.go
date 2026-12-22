// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import "testing"

// The stats port answers the Prometheus exposition; only the sample of the app's connection
// manager counts, not the stats listener's own nor a metric whose name starts the same.
func TestInFlightIsReadFromTheGaugeSampleOnly(t *testing.T) {
	const app = `envoy_http_downstream_rq_active{envoy_http_conn_manager_prefix="app"}`
	for _, tc := range []struct {
		raw  string
		want int64
		ok   bool
	}{
		{app + " 3\n", 3, true},
		{"# TYPE envoy_http_downstream_rq_active gauge\n" + `envoy_http_downstream_rq_active{envoy_http_conn_manager_prefix="stats"} 1` + "\n" + app + " 0\n", 0, true},
		{`envoy_http_downstream_rq_active_total{envoy_http_conn_manager_prefix="app"} 9` + "\n" + app + " 2\n", 2, true},
		{`envoy_http_downstream_rq_active{envoy_http_conn_manager_prefix="stats"} 4` + "\n", 0, false},
		{"", 0, false},
		{app + " many\n", 0, false},
	} {
		got, err := parseInFlight([]byte(tc.raw))
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("parseInFlight(%q) = %d, %v; want %d, ok %v", tc.raw, got, err, tc.want, tc.ok)
		}
	}
}
