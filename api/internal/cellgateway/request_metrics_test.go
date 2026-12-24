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

// Every answer of the gateway is counted by its route, its status and the cell its
// certificate proves, the refusals before the route included: a cell whose certificate or
// status is refused shows there, not only in the agent's log (#1395). A certificate the
// gateway did not verify names no cell, so a client cannot add label values.
func TestGatewayCountsEveryAnswerByRouteStatusAndCell(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active", "cell-9": "retired"})
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	retired, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-9"))
	// The cell CA's certificate for another trust domain names a cell the gateway does not
	// take from it.
	stranger, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf("elsewhere.example", "cell-forged"))
	count := func(route, code, cell string) float64 {
		return testutil.ToFloat64(metrics.CellGatewayRequests.WithLabelValues(route, code, cell))
	}
	before := map[[3]string]float64{}
	cases := [][3]string{
		{cellapi.RouteClaim, "200", "cell-0"}, {cellapi.RouteClaim, "400", "cell-0"}, {cellapi.RouteClaim, "403", "cell-9"},
		{cellapi.RouteDefer, "400", "cell-0"}, {"unmatched", "405", "cell-0"}, {"unmatched", "404", "cell-0"},
		{cellapi.RouteClaim, "401", "unverified"},
	}
	for _, c := range cases {
		before[c] = count(c[0], c[1], c[2])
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
	forgedBefore := count(cellapi.RouteClaim, "401", "cell-forged")
	if status, _, err := g.claim(t, g.client(&stranger), `{"batch":1}`); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("claim with a certificate of another trust domain: %d, %v", status, err)
	}

	for _, c := range cases {
		if got := count(c[0], c[1], c[2]) - before[c]; got != 1 {
			t.Errorf("route %q code %s cell %s rose by %v, want 1", c[0], c[1], c[2], got)
		}
	}
	if got := count(cellapi.RouteClaim, "401", "cell-forged") - forgedBefore; got != 0 {
		t.Errorf("an unverified certificate counted under the cell it names, %v times", got)
	}
}
