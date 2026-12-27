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
	leases  []time.Duration
	err     error
}

func (q *queuedEffects) Consume(_ context.Context, batch int, lease, _ time.Duration, run, deleted func(store.DeliveryActivationEffect)) (int, error) {
	q.batches = append(q.batches, batch)
	q.leases = append(q.leases, lease)
	if q.err != nil {
		return 0, q.err
	}
	n := min(batch, q.left)
	for range n {
		e := store.DeliveryActivationEffect{TenantID: "tn-effects", Environment: "effects-env", DurationSeconds: 3,
			ReleaseCreatedAt: time.Unix(100, 0), ActivatedAt: time.Unix(130, 0)}
		run(e)
		deleted(e)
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

// A claim's lease outlasts its batch of callbacks run to their timeout, or another consumer
// would claim the activations again while they still run: a pass refuses a shorter lease
// before it claims anything, and claims with the default one.
func TestADeliveryEffectsPassRefusesALeaseShorterThanItsCallbacks(t *testing.T) {
	q := &queuedEffects{left: 1}
	_, err := (&DeliveryActivationEffects{Queue: q, Batch: 4, CallbackTimeout: time.Second, Lease: 4 * time.Second}).Pass(context.Background())
	if err == nil || len(q.batches) != 0 {
		t.Fatalf("pass with a lease of 4 callbacks of 1s = %v after %d claims, want a refusal before any", err, len(q.batches))
	}
	if _, err := (&DeliveryActivationEffects{Queue: q}).Pass(context.Background()); err != nil {
		t.Fatalf("pass with the defaults: %v", err)
	}
	if want := []time.Duration{DefaultDeliveryEffectsLease}; len(q.leases) != 1 || q.leases[0] != want[0] {
		t.Fatalf("leases claimed = %v, want %v", q.leases, want)
	}
	if DefaultDeliveryEffectsLease <= time.Duration(DefaultDeliveryEffectsBatch)*(DefaultDeliveryEffectsCallbackTimeout+DefaultDeliveryEffectsDeleteTimeout) {
		t.Fatalf("the default lease %s does not outlast %d callbacks of %s and their deletes of %s", DefaultDeliveryEffectsLease, DefaultDeliveryEffectsBatch, DefaultDeliveryEffectsCallbackTimeout, DefaultDeliveryEffectsDeleteTimeout)
	}
}

// A claim lasts for its callbacks and for their deletes: a lease that outlasts the callbacks
// alone ends while the last delete may still run, and another consumer would claim the
// activation and run its callback again.
func TestADeliveryEffectsPassRefusesALeaseThatItsDeletesOutlast(t *testing.T) {
	const batch, timeout = 2, time.Second
	need := batch * (timeout + DefaultDeliveryEffectsDeleteTimeout)
	q := &queuedEffects{left: 1}
	short := batch*timeout + (need-batch*timeout)/2
	if _, err := (&DeliveryActivationEffects{Queue: q, Batch: batch, CallbackTimeout: timeout, Lease: short}).Pass(context.Background()); err == nil || len(q.batches) != 0 {
		t.Fatalf("pass with a lease of %s, over %d callbacks of %s but under their deletes = %v after %d claims, want a refusal before any", short, batch, timeout, err, len(q.batches))
	}
	if _, err := (&DeliveryActivationEffects{Queue: q, Batch: batch, CallbackTimeout: timeout, Lease: need + time.Second}).Pass(context.Background()); err != nil {
		t.Fatalf("pass with a lease of %s: %v", need+time.Second, err)
	}
}
