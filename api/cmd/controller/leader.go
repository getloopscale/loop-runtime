// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/leader"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// leaderLoopName is the lease the controller binary takes in the
// leader_generations table, paired with cell_id from config. It is the same
// lease the API takes when it runs the loops itself.
const leaderLoopName = leader.BackgroundLoopsLeaseName

// runHeartbeat keeps the leader lease with leader.Hold, a heartbeat every
// timers.interval, and sends how it ended on ended, which must have room for
// one value. When the lease is fenced, or no heartbeat succeeded within
// the renewal deadline (#831), it sets LeaderStatus=0 and invokes
// cancelRoot(), which cascades to all loop contexts. The process then exits
// via the normal shutdown path and Kubernetes restarts it; the next Acquire
// will either succeed (we become the new leader) or block until the peer dies.
func runHeartbeat(
	ctx context.Context,
	wg *sync.WaitGroup,
	acquirer leader.Heartbeater,
	lease *leader.Lease,
	timers leaseTimers,
	logger *slog.Logger,
	cancelRoot context.CancelFunc,
	ended chan<- leader.HoldEnd,
) {
	defer wg.Done()
	ticker := time.NewTicker(timers.interval)
	defer ticker.Stop()
	end := leader.Hold(ctx, acquirer, lease, timers.renewed, timers.renewDeadline, ticker.C, timers.clock, func(err error) {
		logger.Warn("leader heartbeat failed, will retry until the renewal deadline", "error", err, "renew_deadline", timers.renewDeadline)
	})
	ended <- end
	switch end {
	case leader.HoldDone:
		return
	case leader.HoldFenced:
		logger.Error("leader heartbeat fenced: another controller has taken over, exiting")
	case leader.HoldExpired:
		logger.Error("leader lease not renewed within its deadline: stopping the loops and exiting",
			"renew_deadline", timers.renewDeadline)
	}
	metrics.LeaderStatus.Set(0)
	cancelRoot()
}

// leaseTimers are the times runHeartbeat keeps the lease by.
type leaseTimers struct {
	// renewed is when the Acquire that took the lease was sent.
	renewed time.Time
	// renewDeadline is how long the lease may go without a successful
	// heartbeat before the loops stop (leader.Config.RenewDeadline).
	renewDeadline time.Duration
	// interval paces the heartbeats.
	interval time.Duration
	clock    leader.Clock
}

// leaseTaker is the part of leader.Acquirer acquireLeaderLease uses.
type leaseTaker interface {
	Acquire(ctx context.Context, name, cellID, holder string) (*leader.Lease, error)
}

// errLeaseAnsweredLate: the Acquire answered at or after the renewal
// deadline, so the lease it returned may be stale already.
var errLeaseAnsweredLate = errors.New("leader lease answered after its renewal deadline")

// acquireLeaderLease takes the loops lease for cellID, waiting no longer than
// the renewal deadline, and returns it with the timers runHeartbeat keeps it
// by. The database stamped the lease no earlier than the Acquire's send, so
// the deadline runs from the send, and a lease answered at or after it is
// refused (errLeaseAnsweredLate) rather than run under (#831).
func acquireLeaderLease(ctx context.Context, acquirer leaseTaker, cellID, holder string, cfg leader.Config, clock leader.Clock) (*leader.Lease, leaseTimers, error) {
	timers := leaseTimers{renewDeadline: cfg.RenewDeadline(), interval: cfg.HeartbeatInterval, clock: clock}
	timers.renewed = clock.Now()
	acquireCtx, cancel := context.WithTimeout(ctx, timers.renewDeadline)
	defer cancel()
	lease, err := acquirer.Acquire(acquireCtx, leaderLoopName, cellID, holder)
	if err != nil {
		return nil, leaseTimers{}, err
	}
	if late := clock.Now().Sub(timers.renewed); late >= timers.renewDeadline {
		return lease, leaseTimers{}, fmt.Errorf("%w: answered %s after its send, deadline %s", errLeaseAnsweredLate, late, timers.renewDeadline)
	}
	return lease, timers, nil
}

// leaseReleaser is the part of leader.Acquirer releaseLeaseAtShutdown uses.
type leaseReleaser interface {
	Release(ctx context.Context, lease *leader.Lease) error
}

// releaseLeaseAtShutdown releases lease on the way out unless the heartbeat
// reported on ended that it went unrenewed past its deadline
// (releaseAtShutdown). It reports whether it released.
func releaseLeaseAtShutdown(releaser leaseReleaser, lease *leader.Lease, ended <-chan leader.HoldEnd, logger *slog.Logger) bool {
	end := leader.HoldDone
	select {
	case end = <-ended:
	default:
	}
	if !releaseAtShutdown(end) {
		logger.Warn("leader lease not released: it went unrenewed past its deadline, so it is left to go stale")
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := releaser.Release(ctx, lease); err != nil && !errors.Is(err, leader.ErrFenced) {
		logger.Warn("leader release failed", "error", err)
	}
	return true
}

// releaseAtShutdown is whether the controller releases its lease on the way
// out, which lets the next holder take it at once: not after the lease went
// unrenewed past its deadline, since a statement the loops sent may still be
// in flight and the lease should go stale on its own first (#831).
func releaseAtShutdown(end leader.HoldEnd) bool {
	return end != leader.HoldExpired
}
