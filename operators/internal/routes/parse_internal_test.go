// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import "testing"

// The admin answers the filtered stats as "<name>: <value>" lines; only the gauge's own line
// counts.
func TestInFlightIsReadFromTheGaugeLineOnly(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"cluster.app.upstream_rq_active: 3\n", 3, true},
		{"cluster.app.upstream_rq_active_total: 9\ncluster.app.upstream_rq_active: 0\n", 0, true},
		{"cluster.other.upstream_rq_active: 4\n", 0, false},
		{"", 0, false},
		{"cluster.app.upstream_rq_active: many\n", 0, false},
	} {
		got, err := parseInFlight([]byte(tc.raw))
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("parseInFlight(%q) = %d, %v; want %d, ok %v", tc.raw, got, err, tc.want, tc.ok)
		}
	}
}
