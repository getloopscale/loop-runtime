// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryrestore

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// segmentSize is the WAL segment size of the platform's clusters (PostgreSQL's default).
const segmentSize = 16 << 20

// at is a position in segment n of timeline 1, past its start.
func at(n uint64) Position { return Position{Timeline: 1, LSN: n*segmentSize + 0x100} }

// bound is a bound version in retention, written by a writer that saw only its timeline.
func bound(p Position) Version {
	return Version{Position: p, Locked: true, Timelines: []uint32{p.Timeline}}
}

// fence is the version Begin puts before it lists.
var fence = Version{Fence: true, Locked: true}

type fakeBounds struct {
	versions []Version
	fenceErr error
	listErr  error
	// calls records the order of the calls, and the generation of the fence.
	calls *[]string
}

func (b fakeBounds) Fence(_ context.Context, generation int64) error {
	if b.calls != nil {
		*b.calls = append(*b.calls, fmt.Sprintf("fence %d", generation))
	}
	return b.fenceErr
}

func (b fakeBounds) Versions(context.Context) ([]Version, error) {
	if b.calls != nil {
		*b.calls = append(*b.calls, "list")
	}
	return b.versions, b.listErr
}

type began struct {
	generation int64
	complete   bool
}

type fakeDatabase struct {
	end      Position
	endErr   error
	beginErr error
	began    []began
}

func (d *fakeDatabase) ReplayEnd(context.Context) (Position, error) { return d.end, d.endErr }

func (d *fakeDatabase) BeginRestore(_ context.Context, generation int64, historyComplete bool) error {
	d.began = append(d.began, began{generation, historyComplete})
	return d.beginErr
}

// begin runs the procedure at generation 7 and returns what it asked the database.
func begin(t *testing.T, end Position, versions ...Version) (Result, []began) {
	t.Helper()
	db := &fakeDatabase{end: end}
	res, err := Begin(context.Background(), Procedure{Bounds: fakeBounds{versions: versions}, Database: db, Generation: 7})
	if err != nil {
		t.Fatal(err)
	}
	return res, db.began
}

func requireRecovery(t *testing.T, res Result, calls []began) {
	t.Helper()
	if want := (began{7, false}); len(calls) != 1 || calls[0] != want {
		t.Fatalf("the database was asked %v, want %v", calls, []began{want})
	}
	if res.HistoryComplete || res.Why == "" {
		t.Errorf("result %+v: want an incomplete history that says why", res)
	}
}

func requireComplete(t *testing.T, res Result, calls []began) {
	t.Helper()
	if want := (began{7, true}); len(calls) != 1 || calls[0] != want {
		t.Fatalf("the database was asked %v, want %v", calls, []began{want})
	}
	if !res.HistoryComplete || res.Why != "" {
		t.Errorf("result %+v: want a complete history", res)
	}
}

func TestRestoreThatReachesTheBoundIsComplete(t *testing.T) {
	res, calls := begin(t, at(3), bound(at(2)), bound(at(3)))
	requireComplete(t, res, calls)
}

func TestRestorePastTheBoundIsComplete(t *testing.T) {
	res, calls := begin(t, at(3), bound(at(2)))
	requireComplete(t, res, calls)
}

// Recovery stops at the first segment the archive lacks, so a segment lost at or below the
// bound ends the replay below it (formal/delivery/RestoreCompleteness.tla).
func TestRestoreWithASegmentMissingBelowTheBoundRequiresRecovery(t *testing.T) {
	res, calls := begin(t, at(2), bound(at(4)))
	requireRecovery(t, res, calls)
}

// A segment lost above the bound holds no confirmed commit: the primary confirms nothing past
// the bound. The model's witness CompleteDespiteGapUnreached is this case.
func TestRestoreWithASegmentMissingAboveTheBoundIsComplete(t *testing.T) {
	res, calls := begin(t, at(3), bound(at(3)))
	requireComplete(t, res, calls)
}

func TestRestoreEndingBelowTheBoundRequiresRecovery(t *testing.T) {
	res, calls := begin(t, at(3), bound(at(2)), bound(at(5)))
	requireRecovery(t, res, calls)
	justBelow := Position{Timeline: 1, LSN: at(5).LSN - 1}
	res, calls = begin(t, justBelow, bound(at(5)))
	requireRecovery(t, res, calls)
}

// Retention ends in write order. Once the newest bound left is out of it, a newer and higher
// one may have expired and been deleted.
func TestRestoreWhoseNewestBoundIsOutOfRetentionRequiresRecovery(t *testing.T) {
	res, calls := begin(t, at(3), bound(at(2)), Version{Position: at(3)})
	requireRecovery(t, res, calls)
}

// The writer's PUTs are conditional, so the bounds grow in write order. A lower bound after a
// higher one means that broke, and the newest no longer stands for the rest.
func TestRestoreWithABoundLowerThanAnEarlierOneRequiresRecovery(t *testing.T) {
	res, calls := begin(t, at(6), bound(at(5)), bound(at(2)), fence)
	requireRecovery(t, res, calls)
}

// The restore's own fence is no bound, whatever position it carries.
func TestRestoreJudgesTheBoundsAndNotTheFence(t *testing.T) {
	res, calls := begin(t, at(3), bound(at(5)), Version{Position: at(3), Fence: true, Locked: true})
	requireRecovery(t, res, calls)
	res, calls = begin(t, at(3), Version{Position: at(3), Fence: true, Locked: true})
	requireRecovery(t, res, calls)
}

// A timeline that branched off another may not hold what the other confirmed past its fork,
// so positions on two timelines do not compare, in either order and on any version.
func TestRestoreAcrossTimelinesRequiresRecovery(t *testing.T) {
	on := func(tl uint32, n uint64) Position { return Position{Timeline: tl, LSN: at(n).LSN} }
	for name, c := range map[string]struct {
		end      Position
		versions []Version
	}{
		"bound on a later timeline":            {on(1, 3), []Version{bound(on(2, 1))}},
		"bound on an earlier timeline":         {on(2, 3), []Version{bound(on(1, 1))}},
		"an older version on another timeline": {on(1, 3), []Version{bound(on(2, 1)), bound(on(1, 2))}},
	} {
		t.Run(name, func(t *testing.T) {
			res, calls := begin(t, c.end, c.versions...)
			requireRecovery(t, res, calls)
		})
	}
}

func TestRestoreWithoutABoundRequiresRecovery(t *testing.T) {
	res, calls := begin(t, at(3))
	requireRecovery(t, res, calls)
}

// LSN 0 is PostgreSQL's invalid position, and timeline 0 does not exist: neither is evidence.
// A replay's end at LSN 0 is below every valid bound, so the bound alone refuses it.
func TestRestoreWithAnInvalidPositionRequiresRecovery(t *testing.T) {
	res, calls := begin(t, Position{Timeline: 1}, bound(Position{Timeline: 1}))
	requireRecovery(t, res, calls)
	res, calls = begin(t, at(3), bound(Position{Timeline: 1}))
	requireRecovery(t, res, calls)
	res, calls = begin(t, Position{LSN: at(3).LSN}, bound(Position{LSN: at(2).LSN}))
	requireRecovery(t, res, calls)
}

// The fence comes before the listing: a PUT in flight lands before it or not at all.
func TestRestoreFencesTheObjectBeforeListingIt(t *testing.T) {
	var calls []string
	db := &fakeDatabase{end: at(3)}
	if _, err := Begin(context.Background(), Procedure{
		Bounds: fakeBounds{versions: []Version{bound(at(3))}, calls: &calls}, Database: db, Generation: 7,
	}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "fence 7" || calls[1] != "list" {
		t.Errorf("calls = %v, want the fence and then the listing", calls)
	}
}

// A procedure that cannot fence, list or read the replay's end opens no generation: it has
// not decided, and a generation it opened would be the one recovery compares against.
func TestRestoreThatCannotLookBeginsNothing(t *testing.T) {
	down := errors.New("connection refused")
	for name, c := range map[string]struct {
		bounds fakeBounds
		db     *fakeDatabase
	}{
		"fence":      {fakeBounds{versions: []Version{bound(at(3))}, fenceErr: down}, &fakeDatabase{end: at(3)}},
		"listing":    {fakeBounds{listErr: down}, &fakeDatabase{end: at(3)}},
		"replay end": {fakeBounds{versions: []Version{bound(at(3))}}, &fakeDatabase{end: at(3), endErr: down}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Begin(context.Background(), Procedure{Bounds: c.bounds, Database: c.db, Generation: 7})
			if !errors.Is(err, down) {
				t.Errorf("err = %v, want %v", err, down)
			}
			if len(c.db.began) != 0 {
				t.Errorf("the database was asked %v", c.db.began)
			}
		})
	}
}

// delivery_begin_restore may commit and lose its answer: the error says the generation may
// be open, so a rerun takes a new one instead of failing on the same.
func TestRestoreWhoseBeginFailsSaysTheGenerationMayBeOpen(t *testing.T) {
	down := errors.New("connection reset")
	db := &fakeDatabase{end: at(3), beginErr: down}
	_, err := Begin(context.Background(), Procedure{Bounds: fakeBounds{versions: []Version{bound(at(3))}}, Database: db, Generation: 7})
	if !errors.Is(err, ErrMaybeBegun) || !errors.Is(err, down) {
		t.Errorf("err = %v, want %v wrapping %v", err, ErrMaybeBegun, down)
	}
}

func TestRestoreTakesGenerationTwoAndNotBelow(t *testing.T) {
	db := &fakeDatabase{end: at(3)}
	if _, err := Begin(context.Background(), Procedure{Bounds: fakeBounds{versions: []Version{bound(at(3))}}, Database: db, Generation: 1}); !errors.Is(err, ErrNoGeneration) || len(db.began) != 0 {
		t.Errorf("generation 1: err = %v, asked %v", err, db.began)
	}
	db = &fakeDatabase{end: at(3)}
	if _, err := Begin(context.Background(), Procedure{Bounds: fakeBounds{versions: []Version{bound(at(3))}}, Database: db, Generation: 2}); err != nil || len(db.began) != 1 {
		t.Errorf("generation 2: err = %v, asked %v", err, db.began)
	}
}

// What a real Begin lists: the bounds, then its own fence. The newest bound may repeat
// (the daily re-put), and an older one may be out of retention.
func TestRestoreThatListsItsOwnFenceIsJudgedByTheBounds(t *testing.T) {
	expired := bound(at(2))
	expired.Locked = false
	for name, versions := range map[string][]Version{
		"one bound":            {bound(at(2)), fence},
		"a repeated bound":     {bound(at(2)), bound(at(2)), fence},
		"an older one expired": {expired, bound(at(3)), fence},
	} {
		t.Run(name, func(t *testing.T) {
			res, calls := begin(t, at(3), versions...)
			requireComplete(t, res, calls)
		})
	}
	res, calls := begin(t, at(3), expired)
	requireRecovery(t, res, calls)
}

// A failover opens a timeline whose fork may come before a commit the old one confirmed.
// Once the old timeline's bounds expire, only the timelines the newest bound carries say so
// (Codex review round 2 of #1551).
func TestRestoreAfterAFailoverWhoseOldBoundsExpiredRequiresRecovery(t *testing.T) {
	on2 := Position{Timeline: 2, LSN: at(6).LSN}
	carried := Version{Position: on2, Locked: true, Timelines: []uint32{1, 2}}
	res, calls := begin(t, on2, carried, carried, fence)
	requireRecovery(t, res, calls)
	res, calls = begin(t, Position{Timeline: 1, LSN: at(3).LSN}, bound(at(1)), bound(Position{Timeline: 2, LSN: at(2).LSN}))
	requireRecovery(t, res, calls)
}

func TestRestoreWithGenerationZeroCallsNothing(t *testing.T) {
	var calls []string
	db := &fakeDatabase{end: at(3)}
	_, err := Begin(context.Background(), Procedure{Bounds: fakeBounds{versions: []Version{bound(at(3))}, calls: &calls}, Database: db, Generation: 0})
	if !errors.Is(err, ErrNoGeneration) || len(calls) != 0 || len(db.began) != 0 {
		t.Errorf("generation 0: err = %v, bound calls %v, database calls %v", err, calls, db.began)
	}
}

// on is a bound in retention at n on timeline tl, carrying the timelines given.
func on(tl uint32, n uint64, carried ...uint32) Version {
	return Version{Position: Position{Timeline: tl, LSN: at(n).LSN}, Locked: true, Timelines: carried}
}

// Every bound is judged, not only the first or the newest, and every timeline it carries
// (Codex review round 3 of #1551).
func TestRestoreJudgesEveryBoundAndEveryTimelineItCarries(t *testing.T) {
	end1 := Position{Timeline: 1, LSN: at(3).LSN}
	end2 := Position{Timeline: 2, LSN: at(3).LSN}
	for name, c := range map[string]struct {
		end      Position
		versions []Version
	}{
		"a middle bound on another timeline":         {end1, []Version{on(1, 1, 1), on(2, 2, 2), on(1, 3, 1)}},
		"an older bound on a lower timeline":         {end2, []Version{on(1, 1, 1), on(2, 2, 2)}},
		"another timeline carried second":            {end2, []Version{on(2, 2, 2, 1)}},
		"another timeline carried by the newest":     {end1, []Version{on(1, 1, 1), on(1, 2, 1, 2)}},
		"a bound past a fence, above the replay end": {end1, []Version{on(1, 2, 1), fence, on(1, 5, 1), fence}},
		"a bound that carries nothing":               {end2, []Version{on(2, 3)}},
		"a bound that drops its own timeline":        {end2, []Version{on(2, 3, 1)}},
		"a refresh that dropped the other timeline":  {end2, []Version{on(2, 3, 1, 2), on(2, 3, 2)}},
		"a refresh that carries nothing":             {end2, []Version{on(2, 3, 1, 2), on(2, 3)}},
	} {
		t.Run(name, func(t *testing.T) {
			res, calls := begin(t, c.end, c.versions...)
			requireRecovery(t, res, calls)
		})
	}
}

func TestCompleteRestoreReportsTheBoundAndTheReplayEnd(t *testing.T) {
	res, calls := begin(t, at(3), bound(at(2)), fence)
	requireComplete(t, res, calls)
	if res.Bound != at(2) || res.ReplayEnd != at(3) {
		t.Errorf("result %+v: want bound %s and replay end %s", res, at(2), at(3))
	}
}
