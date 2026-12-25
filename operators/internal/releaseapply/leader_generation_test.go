// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"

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
