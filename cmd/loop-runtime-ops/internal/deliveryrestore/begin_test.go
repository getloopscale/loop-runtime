// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryrestore

import (
	"context"
	"errors"
	"testing"
)

// segmentSize is the WAL segment size of the platform's clusters (PostgreSQL's default).
const segmentSize = 16 << 20

// at is a position in segment n of timeline 1, past its start.
func at(n uint64) Position { return Position{Timeline: 1, LSN: n*segmentSize + 0x100} }

// fakeBounds holds every version of the bound object, newest first.
type fakeBounds struct {
	versions []Position
	err      error
}

func (c fakeBounds) Versions(context.Context) ([]Position, error) { return c.versions, c.err }

type began struct {
	generation int64
	complete   bool
}

type fakeDatabase struct {
	end   Position
	began []began
}

func (d *fakeDatabase) ReplayEnd(context.Context) (Position, error) { return d.end, nil }

func (d *fakeDatabase) BeginRestore(_ context.Context, generation int64, historyComplete bool) error {
	d.began = append(d.began, began{generation, historyComplete})
	return nil
}

// begin runs the procedure at generation 7 and returns what it asked the database.
func begin(t *testing.T, bounds fakeBounds, end Position) (Result, []began) {
	t.Helper()
	db := &fakeDatabase{end: end}
	res, err := Begin(context.Background(), Procedure{Bounds: bounds, Database: db, Generation: 7})
	if err != nil {
		t.Fatal(err)
	}
	return res, db.began
}

func requireRecovery(t *testing.T, res Result, calls []began) {
	t.Helper()
	if want := []began{{7, false}}; len(calls) != 1 || calls[0] != want[0] {
		t.Fatalf("the database was asked %v, want %v", calls, want)
	}
	if res.HistoryComplete || res.Why == "" {
		t.Errorf("result %+v: want an incomplete history that says why", res)
	}
}

// Recovery stops at the first segment the archive lacks, so a segment lost at or below the
// bound ends the replay below it (formal/delivery/RestoreCompleteness.tla).
func TestRestoreWithASegmentMissingBelowTheBoundRequiresRecovery(t *testing.T) {
	res, calls := begin(t, fakeBounds{versions: []Position{at(4)}}, at(2))
	requireRecovery(t, res, calls)
}

// A segment lost above the bound holds no confirmed commit: the primary confirms nothing past
// the bound. The model's witness CompleteDespiteGapUnreached is this case.
func TestRestoreWithASegmentMissingAboveTheBoundIsComplete(t *testing.T) {
	res, calls := begin(t, fakeBounds{versions: []Position{at(3)}}, at(3))
	if want := (began{7, true}); len(calls) != 1 || calls[0] != want {
		t.Fatalf("the database was asked %v, want %v", calls, want)
	}
	if !res.HistoryComplete {
		t.Errorf("result %+v: want a complete history", res)
	}
}

// The bound is where the primary may confirm up to; a replay that ends before it may have
// lost a confirmed commit.
func TestRestoreEndingBelowTheBoundRequiresRecovery(t *testing.T) {
	res, calls := begin(t, fakeBounds{versions: []Position{at(5)}}, at(3))
	requireRecovery(t, res, calls)
}

// The newest version of the object may be lower than an older one: a version deleted under
// governance mode, or an old one written again. The highest of every version counts.
func TestRestoreJudgesTheHighestBoundOfEveryVersion(t *testing.T) {
	res, calls := begin(t, fakeBounds{versions: []Position{at(2), at(5)}}, at(3))
	requireRecovery(t, res, calls)
}

// A position on another timeline does not compare by its LSN alone.
func TestRestoreOnAnotherTimelineThanTheBoundRequiresRecovery(t *testing.T) {
	bound := Position{Timeline: 2, LSN: at(1).LSN}
	res, calls := begin(t, fakeBounds{versions: []Position{bound}}, at(3))
	requireRecovery(t, res, calls)
}

// Without a bound nothing proves that the replay reached what the primary confirmed.
func TestRestoreWithoutABoundRequiresRecovery(t *testing.T) {
	res, calls := begin(t, fakeBounds{}, at(3))
	requireRecovery(t, res, calls)
}

func TestRestoreThatCoversTheBoundIsComplete(t *testing.T) {
	res, calls := begin(t, fakeBounds{versions: []Position{at(3), at(2)}}, at(3))
	if want := (began{7, true}); len(calls) != 1 || calls[0] != want {
		t.Fatalf("the database was asked %v, want %v", calls, want)
	}
	if !res.HistoryComplete {
		t.Errorf("result %+v: want a complete history", res)
	}
}

// A procedure that cannot read the bound opens no generation: it has
// not decided, and a generation it opened would be the one recovery compares against.
func TestRestoreThatCannotLookBeginsNothing(t *testing.T) {
	down := errors.New("connection refused")
	db := &fakeDatabase{end: at(3)}
	_, err := Begin(context.Background(), Procedure{Bounds: fakeBounds{err: down}, Database: db, Generation: 7})
	if !errors.Is(err, down) {
		t.Errorf("err = %v, want %v", err, down)
	}
	if len(db.began) != 0 {
		t.Errorf("the database was asked %v", db.began)
	}
}

// A timeline continues the positions of the one it branched from: a bound written before a
// failover compares with a replay that ended on the new timeline by its LSN.
func TestRestoreComparesABoundOfAnOlderTimelineByItsPosition(t *testing.T) {
	end := Position{Timeline: 2, LSN: at(3).LSN}
	res, calls := begin(t, fakeBounds{versions: []Position{at(2), {Timeline: 2, LSN: at(3).LSN}}}, end)
	if want := (began{7, true}); len(calls) != 1 || calls[0] != want {
		t.Fatalf("the database was asked %v, want %v", calls, want)
	}
	res, calls = begin(t, fakeBounds{versions: []Position{at(5), {Timeline: 2, LSN: at(3).LSN}}}, end)
	requireRecovery(t, res, calls)
}

func TestRestoreWithoutAGenerationBeginsNothing(t *testing.T) {
	db := &fakeDatabase{end: at(3)}
	_, err := Begin(context.Background(), Procedure{Bounds: fakeBounds{versions: []Position{at(3)}}, Database: db, Generation: 1})
	if !errors.Is(err, ErrNoGeneration) || len(db.began) != 0 {
		t.Errorf("generation 1: err = %v, asked %v", err, db.began)
	}
}
