// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliverydecision

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// claims hands out its rollbacks in claims of at most the limit asked, then err once they are
// gone, when err is set.
type claims struct {
	left  []ports.EndedDeliveryRollback
	err   error
	calls int
}

func (c *claims) ClaimEndedRollbacks(_ context.Context, limit int) ([]ports.EndedDeliveryRollback, error) {
	c.calls++
	if len(c.left) == 0 && c.err != nil {
		return nil, c.err
	}
	n := min(limit, len(c.left))
	out := c.left[:n]
	c.left = c.left[n:]
	return out, nil
}

func counted(tenant, status string) float64 {
	return testutil.ToFloat64(metrics.RollbacksTotal.WithLabelValues(tenant, "production", status))
}

// A pass claims until a claim comes back short, and counts each rollback by its outcome.
func TestRollbackCounterCountsEveryClaimByOutcome(t *testing.T) {
	tenant := "ten-rollback-counter-outcomes"
	store := &claims{left: []ports.EndedDeliveryRollback{
		{TenantID: tenant, Environment: "production", Succeeded: true},
		{TenantID: tenant, Environment: "production", Succeeded: false},
		{TenantID: tenant, Environment: "production", Succeeded: true},
	}}
	c := &RollbackCounter{Store: store, Batch: 2}

	n, err := c.Pass(context.Background())

	if err != nil || n != 3 {
		t.Fatalf("Pass = %d, %v; want 3, nil", n, err)
	}
	if store.calls != 2 {
		t.Fatalf("claims = %d, want 2: a full claim of 2, then a short one", store.calls)
	}
	if got := counted(tenant, metrics.RollbackSucceeded); got != 2 {
		t.Fatalf("success = %v, want 2", got)
	}
	if got := counted(tenant, metrics.RollbackFailed); got != 1 {
		t.Fatalf("failed = %v, want 1", got)
	}
}

// A claim that fails ends the pass with its error, after counting what earlier claims took.
func TestRollbackCounterStopsOnAClaimThatFails(t *testing.T) {
	tenant := "ten-rollback-counter-error"
	refused := errors.New("refused")
	store := &claims{left: []ports.EndedDeliveryRollback{{TenantID: tenant, Environment: "production", Succeeded: true}}, err: refused}
	c := &RollbackCounter{Store: store, Batch: 1}

	n, err := c.Pass(context.Background())

	if !errors.Is(err, refused) || n != 1 {
		t.Fatalf("Pass = %d, %v; want 1 and the claim's error", n, err)
	}
	if got := counted(tenant, metrics.RollbackSucceeded); got != 1 {
		t.Fatalf("success = %v, want 1: the first claim is counted", got)
	}
}
