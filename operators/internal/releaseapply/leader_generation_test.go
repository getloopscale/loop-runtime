// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// leader is the fixture's applier under another leader generation, with the same connection.
func (f *effectsFixture) leader(generation int64) *releaseapply.Applier {
	a := *f.applier
	a.Generation = generation
	return &a
}

func (f *effectsFixture) recordGeneration(t *testing.T) int64 {
	t.Helper()
	r, err := f.writes.Get(context.Background(), releaseapply.Environment(f.release))
	if err != nil {
		t.Fatal(err)
	}
	return r.Generation
}

// A later leader advances the environment's record to its generation before its first write,
// and from then on the earlier leader writes nothing there, neither an effect nor a status.
func TestALaterLeaderAdvancesTheRecordAndTheEarlierOneWritesNothing(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	if err := f.apply(t); err != nil {
		t.Fatalf("the pass of leader generation 1: %v", err)
	}
	later := f.leader(2)
	if _, err := later.Apply(ctx, read(t, key)); err != nil {
		t.Fatalf("the pass of leader generation 2: %v, want it to advance the record and apply", err)
	}
	if got := f.recordGeneration(t); got != 2 {
		t.Fatalf("the record is at generation %d after the later leader's pass, want 2", got)
	}
	before := len(f.sink.all())
	if _, err := f.applier.Apply(ctx, read(t, key)); !errors.Is(err, barrier.ErrStaleGeneration) {
		t.Fatalf("the pass of the earlier leader: %v, want %v", err, barrier.ErrStaleGeneration)
	}
	stale := read(t, key)
	st := *stale.Status.DeepCopy()
	st.ObservedGeneration = stale.Generation
	if err := f.applier.RecordStatus(ctx, stale, st); !errors.Is(err, barrier.ErrStaleGeneration) {
		t.Fatalf("a status write of the earlier leader: %v, want %v", err, barrier.ErrStaleGeneration)
	}
	if e := f.inNamespace(before); len(e) != 0 {
		t.Fatalf("the earlier leader wrote after the later one took over: %+v", e)
	}
	if got := f.recordGeneration(t); got != 2 {
		t.Fatalf("the record is at generation %d after the earlier leader's passes, want 2", got)
	}
}

// A later leader's first write to an environment is a status write: it advances the record
// too, and the earlier leader's status write is refused after it.
func TestALaterLeadersStatusWriteAdvancesTheRecord(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	if err := f.apply(t); err != nil {
		t.Fatalf("the pass of leader generation 1: %v", err)
	}
	release := read(t, key)
	st := *release.Status.DeepCopy()
	st.ObservedGeneration = release.Generation
	if err := f.leader(2).RecordStatus(ctx, release, st); err != nil {
		t.Fatalf("the status write of leader generation 2: %v, want it to advance the record and write", err)
	}
	if got := f.recordGeneration(t); got != 2 {
		t.Fatalf("the record is at generation %d after the later leader's status write, want 2", got)
	}
	stale := read(t, key)
	if err := f.applier.RecordStatus(ctx, stale, st); !errors.Is(err, barrier.ErrStaleGeneration) {
		t.Fatalf("the earlier leader's status write after it: %v, want %v", err, barrier.ErrStaleGeneration)
	}
}

// An attempt of the earlier leader that may still be stored holds the later leader's first
// write: the record advances, and nothing is sent until that attempt ends on its evidence.
func TestALaterLeaderWritesNothingWhileAnEarlierAttemptIsOpen(t *testing.T) {
	var f *effectsFixture
	f = effectsFor(t, faults{denyRoots: true, lose: func(req *http.Request) bool {
		return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/ownershiproots")
	}})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	if err := f.apply(t); err == nil {
		t.Fatal("the pass whose root CREATE lost its answer succeeded, want its error")
	}
	if p := f.pending(t); len(p) != 1 {
		t.Fatalf("pending %+v after the unanswered CREATE, want its attempt", p)
	}
	before := len(f.sink.all())
	later := f.leader(2)
	res, err := later.Apply(ctx, read(t, key))
	if err != nil || res.RequeueAfter <= 0 {
		t.Fatalf("the later leader's pass while an attempt of generation 1 is open: %+v, %v; want a requeue", res, err)
	}
	release := read(t, key)
	st := *release.Status.DeepCopy()
	st.ObservedGeneration = release.Generation
	if err := later.RecordStatus(ctx, release, st); !errors.Is(err, barrier.ErrAttemptPending) {
		t.Fatalf("the later leader's status write while an attempt of generation 1 is open: %v, want %v", err, barrier.ErrAttemptPending)
	}
	if e := f.inNamespace(before); len(e) != 0 {
		t.Fatalf("the later leader wrote while an attempt of generation 1 is open: %+v", e)
	}
	if got := f.recordGeneration(t); got != 2 {
		t.Fatalf("the record is at generation %d, want 2: the later leader advances it first", got)
	}
}

// A deposed leader still writes in an environment the new leader has not touched: its record
// is still at the deposed generation. That write is one a late leader of before the handover
// could have sent, and the new leader acts on the environment only once it advanced the record
// and the deposed attempts ended. From the new leader's first write there, every write of the
// deposed one is refused, status included.
func TestADeposedLeaderWritesOnlyWhereTheNewLeaderHasNotWritten(t *testing.T) {
	touched, untouched := effectsFor(t, faults{}), effectsFor(t, faults{})
	ctx := context.Background()
	keyOf := func(f *effectsFixture) types.NamespacedName {
		return types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	}
	// The new leader, generation 2, writes in one environment; the other has no record yet.
	if _, err := touched.leader(2).Apply(ctx, read(t, keyOf(touched))); err != nil {
		t.Fatalf("the new leader's pass in the environment it touches: %v", err)
	}
	refused := func(f *effectsFixture, where string) {
		t.Helper()
		before := len(f.sink.all())
		if _, err := f.applier.Apply(ctx, read(t, keyOf(f))); !errors.Is(err, barrier.ErrStaleGeneration) {
			t.Fatalf("the deposed leader's pass %s: %v, want %v", where, err, barrier.ErrStaleGeneration)
		}
		stale := read(t, keyOf(f))
		st := *stale.Status.DeepCopy()
		st.ObservedGeneration = stale.Generation
		if err := f.applier.RecordStatus(ctx, stale, st); !errors.Is(err, barrier.ErrStaleGeneration) {
			t.Fatalf("the deposed leader's status write %s: %v, want %v", where, err, barrier.ErrStaleGeneration)
		}
		if e := f.inNamespace(before); len(e) != 0 {
			t.Fatalf("the deposed leader wrote %s: %+v", where, e)
		}
	}
	refused(touched, "where the new leader wrote")

	// (a) The deposed leader, generation 1, writes where the new one has not.
	before := len(untouched.sink.all())
	if _, err := untouched.applier.Apply(ctx, read(t, keyOf(untouched))); err != nil {
		t.Fatalf("the deposed leader's pass where the new leader has not written: %v", err)
	}
	if len(untouched.inNamespace(before)) == 0 {
		t.Fatal("the deposed leader wrote nothing where the new leader has not written")
	}
	if got := untouched.recordGeneration(t); got != 1 {
		t.Fatalf("the untouched environment's record is at generation %d, want the deposed 1", got)
	}

	// (b) Once the new leader writes there, the deposed one writes nothing more.
	if _, err := untouched.leader(2).Apply(ctx, read(t, keyOf(untouched))); err != nil {
		t.Fatalf("the new leader's first pass in the environment the deposed one wrote: %v", err)
	}
	if got := untouched.recordGeneration(t); got != 2 {
		t.Fatalf("the record is at generation %d after the new leader's first pass, want 2", got)
	}
	refused(untouched, "after the new leader's first write there")
}

// The fence and the attempt's admission read the record before the write: a later leader can
// advance the record after the earlier leader's attempt was admitted and before its write
// arrives. The barrier decides the write on the record as it is when the write arrives, so
// the earlier leader's status write is refused there and nothing of it is written.
func TestALeaderWhoseRecordMovesOnBeforeItsWriteArrivesWritesNoStatus(t *testing.T) {
	var (
		armed atomic.Bool
		f     *effectsFixture
		moved error
	)
	f = effectsFor(t, faults{refuse: func(req *http.Request) error {
		// The status write is sent after the fence passed and the attempt was admitted.
		if statusPatch(req) && armed.CompareAndSwap(true, false) {
			// Not the request's context: it carries the operator's attempt, and the advance is
			// the later leader's write.
			moved = f.writes.Advance(context.Background(), releaseapply.Environment(f.release), f.applier.Generation+1)
		}
		return nil
	}})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	release := read(t, key)
	if err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "Current")); err != nil {
		t.Fatalf("RecordStatus of the current leader: %v", err)
	}
	armed.Store(true)
	release = read(t, key)
	err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "Stale"))
	if armed.Load() || moved != nil {
		t.Fatalf("the record was not advanced before the status write arrived (armed %v, advance %v)", armed.Load(), moved)
	}
	if err == nil || !strings.Contains(err.Error(), barrier.ErrStaleGeneration.Error()) {
		t.Fatalf("RecordStatus of a leader the record moved past before its write arrived: %v, want a refusal with %q", err, barrier.ErrStaleGeneration)
	}
	if c := meta.FindStatusCondition(read(t, key).Status.Conditions, loopruntimev1.TypeStalled); c == nil || c.Reason != "Current" {
		t.Errorf("Stalled %+v after the stale leader's write, want the reason Current kept", c)
	}
}
