// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliveryrepair is the delivery repair sweep (slice 7 of #1094, plan section 4.5;
// formal/delivery/RepairSweep.tla). Each pass takes one batch of the environments whose
// cell lost the release or holds it under another UID, and has the database issue the
// apply command of their current key again. It also reports the environments it cannot
// repair, whose current command was given up for good or whose operation ended without
// its content: those need a new revision or a compensation, and the gauge they feed is
// what the alert reads.
//
// The sweep runs on the background loops' leader, so the loops' lease is its lease;
// correctness never rests on it, because each repair is one conditional step in the
// database under the environment's lock: two sweeps at once issue one command, since the
// second finds it pending.
package deliveryrepair

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

const (
	// DefaultInterval is the pause between two passes. A lost release is noticed on the
	// cell's next report (every 10 seconds); half a minute more is well inside the
	// delivery and progress deadlines.
	DefaultInterval = 30 * time.Second
	// DefaultBatch is how many environments one pass looks at. The next pass goes on after
	// the last one, and starts over from the first once a batch comes back short.
	DefaultBatch = 100
	// DefaultCallTimeout bounds the repair of one environment, so a held row holds up only
	// that environment.
	DefaultCallTimeout = 10 * time.Second
)

// Store is what the sweep needs of the database, on the worker pool.
type Store interface {
	RepairCandidates(ctx context.Context, after string, limit int) ([]string, error)
	Repair(ctx context.Context, environmentUID string) (ports.DeliveryRepair, error)
}

// Metrics receives what each pass found. Nil records nothing.
type Metrics interface {
	// Redelivered counts one redelivery, by its reason.
	Redelivered(reason string)
	// Unrepairable sets, after a full round over the environments, how many need a new
	// revision or a compensation, by outcome and reason.
	Unrepairable(counts map[Unrepairable]int)
	// Failed counts a repair call or a listing that failed.
	Failed()
}

// Unrepairable names one kind of environment the sweep only reports.
type Unrepairable struct {
	Outcome ports.DeliveryRepairOutcome
	Reason  string
}

// Sweep is the repair sweep. Interval, Batch and CallTimeout take their defaults when zero.
type Sweep struct {
	Store       Store
	Metrics     Metrics
	Interval    time.Duration
	Batch       int
	CallTimeout time.Duration
	Logger      *slog.Logger

	// after is where the next pass goes on; round counts the unrepairable environments of
	// the round in progress, reported is the set the log already named, so an environment
	// that stays unrepairable is logged once, not on every round.
	after    string
	round    map[Unrepairable]int
	reported map[string]ports.DeliveryRepair
	seen     map[string]ports.DeliveryRepair
}

// Start runs a pass every Interval until ctx is done.
func (s *Sweep) Start(ctx context.Context) {
	tick := time.NewTicker(s.interval())
	defer tick.Stop()
	for {
		if err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			s.logger().ErrorContext(ctx, "delivery repair: pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Pass repairs one batch of environments, the batch after the previous pass's last one.
// A repair that fails is logged and counted, and the pass goes on with the next
// environment; a listing that fails ends the pass with its error.
func (s *Sweep) Pass(ctx context.Context) error {
	batch := s.Batch
	if batch <= 0 {
		batch = DefaultBatch
	}
	if s.round == nil {
		s.round, s.seen = map[Unrepairable]int{}, map[string]ports.DeliveryRepair{}
	}
	envs, err := s.Store.RepairCandidates(ctx, s.after, batch)
	if err != nil {
		s.failed()
		return fmt.Errorf("delivery repair: list the environments after %q: %w", s.after, err)
	}
	for _, env := range envs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.repair(ctx, env)
	}
	if len(envs) < batch {
		s.endRound(ctx)
		s.after = ""
		return nil
	}
	s.after = envs[len(envs)-1]
	return nil
}

func (s *Sweep) repair(ctx context.Context, env string) {
	callCtx, cancel := context.WithTimeout(ctx, s.callTimeout())
	defer cancel()
	r, err := s.Store.Repair(callCtx, env)
	log := s.logger()
	switch {
	case err != nil:
		s.failed()
		level := slog.LevelError
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			level = slog.LevelWarn
		}
		log.Log(ctx, level, "delivery repair: repair failed", "environment_uid", env, "error", err)
	case r.Outcome == ports.DeliveryRepairRedelivered:
		if s.Metrics != nil {
			s.Metrics.Redelivered(r.Reason)
		}
		log.InfoContext(ctx, "delivery repair: redelivered the current revision",
			"environment_uid", env, "reason", r.Reason, "placement_epoch", r.PlacementEpoch, "revision", r.Revision)
	case r.Outcome == ports.DeliveryRepairNeedsNewRevision || r.Outcome == ports.DeliveryRepairNeedsCompensation:
		s.round[Unrepairable{Outcome: r.Outcome, Reason: r.Reason}]++
		s.seen[env] = r
		if prev, ok := s.reported[env]; !ok || prev != r {
			log.WarnContext(ctx, "delivery repair: needs a new revision or a compensation",
				"environment_uid", env, "outcome", string(r.Outcome), "reason", r.Reason,
				"placement_epoch", r.PlacementEpoch, "revision", r.Revision)
		}
	}
}

// endRound publishes the counts of the round that just ended and forgets the environments
// it did not see again, so one that becomes unrepairable again is logged again.
func (s *Sweep) endRound(_ context.Context) {
	if s.Metrics != nil {
		s.Metrics.Unrepairable(s.round)
	}
	s.reported = s.seen
	s.round, s.seen = map[Unrepairable]int{}, map[string]ports.DeliveryRepair{}
}

func (s *Sweep) failed() {
	if s.Metrics != nil {
		s.Metrics.Failed()
	}
}

func (s *Sweep) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return DefaultInterval
}

func (s *Sweep) callTimeout() time.Duration {
	if s.CallTimeout > 0 {
		return s.CallTimeout
	}
	return DefaultCallTimeout
}

func (s *Sweep) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}
