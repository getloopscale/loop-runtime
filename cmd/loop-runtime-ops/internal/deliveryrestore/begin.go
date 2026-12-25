// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliveryrestore opens the restore fence of the delivery outbox after the platform's
// PostgreSQL was recovered from its backups (phase 8 of #1062, #1309). It decides whether the
// replay reached every confirmed commit, hypothesis H1 of formal/delivery/RestoreRecovery.tla,
// and calls delivery_begin_restore (migration 000104) with that answer.
//
// A commit is confirmed only once the flush position read after it is at or below the bound,
// a position the primary may confirm up to. A writer puts each bound to a versioned object
// under Object Lock in compliance mode before any commit past the previous one is confirmed,
// with a conditional PUT on the version it read, so the bounds only grow in write order. The
// restore first puts a fence version, also conditional: a PUT in flight then lands before the
// listing or not at all, and a writer that reads the fence stops. Then the newest bound left
// must still be in retention, since retention ends in write order and a newer bound can only
// have been deleted once the newest left is out of it; and the replay must end at or past
// that bound (formal/delivery/RestoreCompleteness.tla). Otherwise the history is incomplete
// and every environment waits in RecoveryRequired.
//
// A segment the archive lost stops the replay there, so a gap at or below the bound is
// incomplete by the same rule, and one above it holds no confirmed commit.
package deliveryrestore

import (
	"context"
	"errors"
	"fmt"
)

// Position is a WAL position on a timeline. LSN 0 is PostgreSQL's invalid position.
type Position struct {
	Timeline uint32
	LSN      uint64
}

func (p Position) String() string {
	return fmt.Sprintf("%d/%X/%X", p.Timeline, p.LSN>>32, p.LSN&0xFFFFFFFF)
}

func (p Position) valid() bool { return p.Timeline >= 1 && p.LSN != 0 }

// Version is one version of the bound object.
type Version struct {
	Position Position
	// Fence marks a version a restore wrote; it is no bound.
	Fence bool
	// Locked says that the version's retention had not ended when it was listed, by the
	// object store's clock.
	Locked bool
	// Timelines are every timeline a bound was ever written on, the version's own
	// included: the writer carries them forward from the version it read. A bound of an
	// older timeline can expire, and this keeps what it said.
	Timelines []uint32
}

// Bounds is the bound object.
type Bounds interface {
	// Fence puts a fence version for generation, conditional on the newest version it read.
	Fence(ctx context.Context, generation int64) error
	// Versions returns every version left of the object, oldest first.
	Versions(ctx context.Context) ([]Version, error)
}

// Database is the recovered cluster, promoted and not yet reached by a serving role.
type Database interface {
	// ReplayEnd is the position where the recovery's replay ended.
	ReplayEnd(ctx context.Context) (Position, error)
	// BeginRestore calls delivery_begin_restore as the schema's owner.
	BeginRestore(ctx context.Context, generation int64, historyComplete bool) error
}

// Procedure is one restore.
type Procedure struct {
	Bounds   Bounds
	Database Database
	// Generation is the restore generation the trust anchor opened for this restore (H2).
	Generation int64
}

// Result is what the restore decided.
type Result struct {
	HistoryComplete bool
	// Why says what made the history incomplete; empty when it is complete.
	Why       string
	ReplayEnd Position
	Bound     Position
}

var (
	// ErrNoGeneration: the procedure was given no restore generation.
	ErrNoGeneration = errors.New("no restore generation")
	// ErrMaybeBegun: delivery_begin_restore failed in a way that may have committed it. The
	// generation may be open, and a rerun must take a new one from the trust anchor.
	ErrMaybeBegun = errors.New("the restore generation may be open")
)

// Begin fences the bound object, decides whether the replay reached every confirmed commit
// and opens the restore generation with that answer. When it cannot fence, list or read the
// replay's end it opens nothing: a generation opened on a guess is what recovery would
// compare against.
func Begin(ctx context.Context, p Procedure) (Result, error) {
	if p.Generation < 2 {
		return Result{}, fmt.Errorf("%w: %d (a restore opens generation 2 or above)", ErrNoGeneration, p.Generation)
	}
	if err := p.Bounds.Fence(ctx, p.Generation); err != nil {
		return Result{}, fmt.Errorf("fence the bound object: %w", err)
	}
	versions, err := p.Bounds.Versions(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("list the bound's versions: %w", err)
	}
	end, err := p.Database.ReplayEnd(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("read the replay's end: %w", err)
	}
	res := judge(versions, end)
	if err := p.Database.BeginRestore(ctx, p.Generation, res.HistoryComplete); err != nil {
		return Result{}, fmt.Errorf("%w: generation %d: %w", ErrMaybeBegun, p.Generation, err)
	}
	return res, nil
}

// judge compares the replay's end with the newest bound left. Positions compare only on one
// timeline: a timeline that branched off another may not hold what the other confirmed past
// its fork, and nothing here reads the archive's timeline history.
func judge(versions []Version, end Position) Result {
	res := Result{ReplayEnd: end}
	var newest *Version
	for i := range versions {
		v := &versions[i]
		if v.Fence {
			continue
		}
		if !v.Position.valid() {
			res.Why = fmt.Sprintf("a bound has the invalid position %s", v.Position)
			return res
		}
		if v.Position.Timeline != end.Timeline {
			res.Bound = v.Position
			res.Why = fmt.Sprintf("a bound is on timeline %d and the replay ended on timeline %d", v.Position.Timeline, end.Timeline)
			return res
		}
		// Every bound carries the timelines before it, its own included. One that does not
		// lost what an older bound said, and one that names another timeline says that
		// timeline may hold a confirmed commit past its fork.
		if !carries(v.Timelines, v.Position.Timeline) {
			res.Bound = v.Position
			res.Why = fmt.Sprintf("the bound %s does not carry its own timeline", v.Position)
			return res
		}
		for _, tl := range v.Timelines {
			if tl != end.Timeline {
				res.Bound = v.Position
				res.Why = fmt.Sprintf("a bound was written on timeline %d and the replay ended on timeline %d: that timeline may hold a confirmed commit past its fork", tl, end.Timeline)
				return res
			}
		}
		if newest != nil && v.Position.LSN < newest.Position.LSN {
			// The writer's conditional PUTs make the bounds grow in write order; a lower one
			// after a higher one means that guarantee broke, and retention no longer tells
			// whether a newer bound was deleted.
			res.Bound = newest.Position
			res.Why = fmt.Sprintf("the bound %s was written after the higher bound %s", v.Position, newest.Position)
			return res
		}
		newest = v
	}
	if newest == nil {
		res.Why = "no bound is left, so nothing says what the primary confirmed"
		return res
	}
	res.Bound = newest.Position
	switch {
	case !newest.Locked:
		res.Why = fmt.Sprintf("the newest bound left, %s, is out of retention: a newer one may have been deleted", newest.Position)
	case end.LSN < newest.Position.LSN:
		res.Why = fmt.Sprintf("the replay ended at %s, below the bound %s: a confirmed commit may be lost", end, newest.Position)
	default:
		res.HistoryComplete = true
	}
	return res
}

func carries(timelines []uint32, timeline uint32) bool {
	for _, tl := range timelines {
		if tl == timeline {
			return true
		}
	}
	return false
}
