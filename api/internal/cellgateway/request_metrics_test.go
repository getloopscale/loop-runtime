// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

// Every answer of the gateway is counted by its route and status, the refusals before the
// route included: a cell whose certificate or status is refused shows there, not only in
// the agent's log (#1395).
func TestGatewayCountsEveryAnswerByRouteAndStatus(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active", "cell-9": "retired"})
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	retired, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-9"))
	count := func(route, code string) float64 {
		return testutil.ToFloat64(metrics.CellGatewayRequests.WithLabelValues(route, code))
	}
	before := map[[2]string]float64{}
	cases := [][2]string{
		{cellapi.RouteClaim, "200"}, {cellapi.RouteClaim, "400"}, {cellapi.RouteClaim, "403"},
		{cellapi.RouteDefer, "400"}, {"unmatched", "405"}, {"unmatched", "404"},
	}
	for _, c := range cases {
		before[c] = count(c[0], c[1])
	}

	if status, _, err := g.claim(t, g.client(&cell0), `{"batch":1}`); err != nil || status != http.StatusOK {
		t.Fatalf("claim: %d, %v", status, err)
	}
	if status, _, err := g.claim(t, g.client(&cell0), `{"batch":0}`); err != nil || status != http.StatusBadRequest {
		t.Fatalf("claim of no command: %d, %v", status, err)
	}
	if status, _, err := g.claim(t, g.client(&retired), `{"batch":1}`); err != nil || status != http.StatusForbidden {
		t.Fatalf("claim as a retired cell: %d, %v", status, err)
	}
	if status, _, err := g.post(t, g.client(&cell0), "/v1/cell/commands/c-1/defer", `not json`); err != nil || status != http.StatusBadRequest {
		t.Fatalf("malformed deferral: %d, %v", status, err)
	}
	resp, err := g.client(&cell0).Get(g.url + "/v1/cell/commands/claim")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if status, _, err := g.post(t, g.client(&cell0), "/v1/cell/elsewhere", `{}`); err != nil || status != http.StatusNotFound {
		t.Fatalf("unknown path: %d, %v", status, err)
	}

	for _, c := range cases {
		if got := count(c[0], c[1]) - before[c]; got != 1 {
			t.Errorf("route %q code %s rose by %v, want 1", c[0], c[1], got)
		}
	}
}
