// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliveryrestore opens the restore fence of the delivery outbox after the platform's
// PostgreSQL was recovered from its backups (phase 8 of #1062, #1309). It decides whether the
// replay reached every confirmed commit, hypothesis H1 of formal/delivery/RestoreRecovery.tla,
// and calls delivery_begin_restore (migration 000104) with that answer.
//
// A commit is confirmed only once the flush position read after it is at or below the bound,
// a position the primary may confirm up to, written to a versioned object under Object Lock
// before any commit past the previous bound is confirmed. So a replay that ends at or past
// the highest bound ever written holds every confirmed commit, and one that ends before it
// may not: the history is then incomplete and every environment waits in RecoveryRequired
// (formal/delivery/RestoreCompleteness.tla). A segment the archive lost stops the replay
// there, so a gap at or below the bound is incomplete by the same rule, and one above it
// holds no confirmed commit.
package deliveryrestore

import (
	"context"
	"errors"
	"fmt"
)

// Position is a WAL position on a timeline.
type Position struct {
	Timeline uint32
	LSN      uint64
}

func (p Position) String() string {
	return fmt.Sprintf("%d/%X/%X", p.Timeline, p.LSN>>32, p.LSN&0xFFFFFFFF)
}

// Bounds reads the bound object.
type Bounds interface {
	// Versions returns the position of every version of the object, in any order. A
	// version written late can be lower than an older one, so no single version is the
	// bound.
	Versions(ctx context.Context) ([]Position, error)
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

// ErrNoGeneration: the procedure was given no restore generation.
var ErrNoGeneration = errors.New("no restore generation")

// Begin decides whether the replay reached every confirmed commit and opens the restore
// generation with that answer. When it cannot read the bound or the replay's end it opens
// nothing: a generation opened on a guess is what recovery would compare against.
func Begin(ctx context.Context, p Procedure) (Result, error) {
	if p.Generation < 2 {
		return Result{}, fmt.Errorf("%w: %d (a restore opens generation 2 or above)", ErrNoGeneration, p.Generation)
	}
	versions, err := p.Bounds.Versions(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("read the bound's versions: %w", err)
	}
	end, err := p.Database.ReplayEnd(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("read the replay's end: %w", err)
	}
	res := judge(versions, end)
	if err := p.Database.BeginRestore(ctx, p.Generation, res.HistoryComplete); err != nil {
		return Result{}, fmt.Errorf("begin restore generation %d: %w", p.Generation, err)
	}
	return res, nil
}

// judge compares the replay's end with the highest bound. A timeline continues the positions
// of the one it branched from, so a bound on an older timeline compares by its LSN. A bound
// on a timeline above the replay's means the replay missed that timeline. A timeline below
// the replay's is taken as its ancestor; following the archive's timeline history files
// would prove it, and is not done yet (#1309).
func judge(versions []Position, end Position) Result {
	res := Result{ReplayEnd: end}
	if len(versions) == 0 {
		res.Why = "no bound was ever written, so nothing says what the primary confirmed"
		return res
	}
	bound := versions[0]
	for _, v := range versions {
		if v.Timeline > end.Timeline {
			res.Bound = v
			res.Why = fmt.Sprintf("a bound is on timeline %d, past the replay's end on timeline %d", v.Timeline, end.Timeline)
			return res
		}
		if v.LSN > bound.LSN {
			bound = v
		}
	}
	res.Bound = bound
	if end.LSN < bound.LSN {
		res.Why = fmt.Sprintf("the replay ended at %s, below the bound %s: a confirmed commit may be lost", end, bound)
		return res
	}
	res.HistoryComplete = true
	return res
}
