// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// queuedEffects is a queue of n activations, consumed batch by batch.
type queuedEffects struct {
	left    int
	batches []int
	err     error
}

func (q *queuedEffects) Consume(_ context.Context, batch int, run func(store.DeliveryActivationEffect)) (int, error) {
	q.batches = append(q.batches, batch)
	if q.err != nil {
		return 0, q.err
	}
	n := min(batch, q.left)
	for range n {
		run(store.DeliveryActivationEffect{TenantID: "tn-effects", Environment: "effects-env", DurationSeconds: 3,
			ReleaseCreatedAt: time.Unix(100, 0), ActivatedAt: time.Unix(130, 0)})
	}
	q.left -= n
	return n, nil
}

// A pass takes batches until one comes back short, so a backlog larger than a batch runs
// in the same pass, and counts each activation once.
func TestADeliveryEffectsPassRunsTheWholeQueue(t *testing.T) {
	q := &queuedEffects{left: 5}
	deploys := func() float64 {
		return testutil.ToFloat64(metrics.DeploysTotal.WithLabelValues("tn-effects", "effects-env", metrics.DeploySucceeded))
	}
	before := deploys()
	n, err := (&DeliveryActivationEffects{Queue: q, Batch: 2}).Pass(context.Background())
	if err != nil || n != 5 {
		t.Fatalf("pass = %d, %v; want 5 and no error", n, err)
	}
	if len(q.batches) != 3 {
		t.Fatalf("batches taken = %v, want 3 (2, 2, then 1 short)", q.batches)
	}
	if got := deploys() - before; got != 5 {
		t.Fatalf("deploys counted = %v, want 5", got)
	}
}

// A queue that fails ends the pass with its error.
func TestADeliveryEffectsPassReturnsTheQueuesError(t *testing.T) {
	boom := errors.New("queue down")
	if _, err := (&DeliveryActivationEffects{Queue: &queuedEffects{err: boom}}).Pass(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("pass = %v, want %v", err, boom)
	}
}
