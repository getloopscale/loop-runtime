// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/leader"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/domain"
)

// leaseAcquirer is the part of leader.Acquirer the API's election uses.
type leaseAcquirer interface {
	Acquire(ctx context.Context, name, cellID, holder string) (*leader.Lease, error)
	Heartbeat(ctx context.Context, lease *leader.Lease) error
	Release(ctx context.Context, lease *leader.Lease) error
}

// loopsElection runs the background loops on at most one process at a time,
// using the same fenced generation lease (leader_generations) as the
// controller binary, under the same name — so the API and the controller can
// never both run the loops.
//
// It replaces a session-scoped pg_try_advisory_lock held on a pooled
// connection. Session locks are re-entrant, so the heartbeat that re-ran
// pg_try_advisory_lock on the holder's connection answered true for as long
// as that connection lived: it could not detect a lost lock, only a dead
// connection (and project Rule 7 forbids session-scoped advisory locks).
type loopsElection struct {
	acquirer leaseAcquirer
	name     string
	cellID   string
	holder   string
	// tick paces both the acquire retries and the heartbeats; production
	// passes a ticker, tests drive it by hand.
	tick   <-chan time.Time
	logger *slog.Logger
	// renewDeadline is how long the lease may go without a successful
	// heartbeat before the loops stop (leader.Config.RenewDeadline).
	renewDeadline time.Duration
	// clock reads the time and runs the renewal deadline's timer; tests drive
	// it by hand.
	clock leader.Clock
}

// run acquires the lease, starts the loops with a context that is cancelled
// when the lease is lost or cannot be renewed in time, keeps it alive, and
// re-enters the election after either. It returns when ctx is done, releasing
// a held lease on the way out.
func (e *loopsElection) run(ctx context.Context, startLoops func(ctx context.Context)) {
	if e.renewDeadline <= 0 || e.clock == nil {
		e.logger.Error("background loops election has no renewal deadline or no clock: the loops will not run here",
			"renew_deadline", e.renewDeadline)
		return
	}
	for {
		lease, renewed, ok := e.acquire(ctx)
		if !ok {
			return
		}
		if late := e.clock.Now().Sub(renewed); late >= e.renewDeadline {
			// The database stamped the lease when the Acquire was sent: it may be
			// stale already, so nothing runs under it.
			e.logger.Error("background loops lease answered after its renewal deadline: no loops under it, re-entering the election",
				"name", lease.Name, "generation", lease.GenerationID, "answered_after", late)
			e.release(lease)
			continue
		}
		e.logger.Info("background loops lease acquired", "name", lease.Name, "generation", lease.GenerationID)
		metrics.LeaderStatus.Set(1)
		loopsCtx, stopLoops := context.WithCancel(ctx)
		startLoops(loopsCtx)
		end := e.hold(ctx, lease, renewed)
		stopLoops()
		metrics.LeaderStatus.Set(0)
		switch end {
		case leader.HoldDone:
			e.release(lease)
			return
		case leader.HoldFenced:
			e.logger.Error("background loops lease fenced: loops stopped, re-entering the election",
				"name", lease.Name, "generation", lease.GenerationID)
		case leader.HoldExpired:
			e.logger.Error("background loops lease not renewed within its deadline: loops stopped, re-entering the election",
				"name", lease.Name, "generation", lease.GenerationID, "renew_deadline", e.renewDeadline)
		}
	}
}

// acquire retries until the lease is held (true) or ctx is done (false). It
// returns the time the successful Acquire was sent: the database stamped the
// lease no earlier, so the renewal deadline runs from it.
func (e *loopsElection) acquire(ctx context.Context) (*leader.Lease, time.Time, bool) {
	for {
		sent := e.clock.Now()
		// An answer after the renewal deadline is not used (run), so the call
		// waits no longer than that.
		acquireCtx, cancel := context.WithTimeout(ctx, e.renewDeadline)
		lease, err := e.acquirer.Acquire(acquireCtx, e.name, e.cellID, e.holder)
		cancel()
		if err == nil {
			return lease, sent, true
		}
		if !errors.Is(err, leader.ErrNotLeader) {
			e.logger.Warn("background loops lease: acquire failed, will retry", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil, time.Time{}, false
		case <-e.tick:
		}
	}
}

// hold keeps the lease with leader.Hold. renewed is when the Acquire that
// took it was sent.
func (e *loopsElection) hold(ctx context.Context, lease *leader.Lease, renewed time.Time) leader.HoldEnd {
	return leader.Hold(ctx, e.acquirer, lease, renewed, e.renewDeadline, e.tick, e.clock, func(err error) {
		e.logger.Warn("background loops lease: heartbeat failed, will retry until the renewal deadline",
			"error", err, "renew_deadline", e.renewDeadline)
	})
}

func (e *loopsElection) release(lease *leader.Lease) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.acquirer.Release(ctx, lease); err != nil && !errors.Is(err, leader.ErrFenced) {
		e.logger.Warn("background loops lease: release failed", "error", err)
	}
}

// newLoopsElection is the election production runs: the background loops
// lease of the default cell, renewed within cfg's renewal deadline on the
// process's clock.
func newLoopsElection(acquirer leaseAcquirer, cfg leader.Config, holder string, tick <-chan time.Time, logger *slog.Logger) *loopsElection {
	return &loopsElection{
		acquirer:      acquirer,
		name:          leader.BackgroundLoopsLeaseName,
		cellID:        domain.DefaultCellID,
		holder:        holder,
		tick:          tick,
		logger:        logger,
		renewDeadline: cfg.RenewDeadline(),
		clock:         leader.SystemClock{},
	}
}

// startLoopsElection runs the loops election in a goroutine, so the HTTP
// server starts at once and standby replicas serve traffic while they wait.
// The lease is the fenced generation lease the controller binary takes, under
// the same name, so the two binaries never run the loops together. With
// LOOP_RUNTIME_DISABLE_LEGACY_LOOPS=true the API does not compete: the controller
// owns the loops.
func startLoopsElection(ctx context.Context, bgWg *sync.WaitGroup, cfg config.Config,
	bgAdapter *db.PgxAdapter, logger *slog.Logger, startLoops func(context.Context)) {
	if cfg.DisableLegacyLoops {
		logger.Info("LOOP_RUNTIME_DISABLE_LEGACY_LOOPS=true — loops will not run here; controller binary owns them")
		metrics.LeaderStatus.Set(0)
		return
	}
	leaderCfg := leader.DefaultConfig()
	ticker := time.NewTicker(leaderCfg.HeartbeatInterval)
	election := newLoopsElection(leader.NewAcquirer(bgAdapter, leaderCfg), leaderCfg, leaseHolder(), ticker.C, logger)
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		defer ticker.Stop()
		election.run(ctx, startLoops)
	}()
}
