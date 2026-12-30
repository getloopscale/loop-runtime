// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package leader

import (
	"context"
	"errors"
	"time"
)

// Clock is the time Hold reads: the process's clock in production
// (SystemClock), a clock driven by hand in tests.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// SystemClock is the process's clock.
type SystemClock struct{}

// Now is time.Now.
func (SystemClock) Now() time.Time { return time.Now() }

// After is time.After.
func (SystemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Heartbeater renews a lease; Acquirer is one.
type Heartbeater interface {
	Heartbeat(ctx context.Context, lease *Lease) error
}

// HoldEnd is why Hold returned.
type HoldEnd int

const (
	// HoldDone: ctx is done.
	HoldDone HoldEnd = iota
	// HoldFenced: another holder owns a higher generation.
	HoldFenced
	// HoldExpired: no heartbeat succeeded within the renewal deadline, so
	// another holder may soon take the lease over.
	HoldExpired
)

// String names the end for logs.
func (e HoldEnd) String() string {
	switch e {
	case HoldDone:
		return "done"
	case HoldFenced:
		return "fenced"
	case HoldExpired:
		return "expired"
	}
	return "unknown"
}

// Hold heartbeats lease on each tick until it is fenced, until no heartbeat
// succeeded within renewDeadline (Config.RenewDeadline), or until ctx is
// done. renewed is when the call that last renewed the lease was sent: the
// Acquire that took it, before the first heartbeat. onError, when set, is
// told each heartbeat error that is not a fence. The caller stops everything
// it runs under the lease when Hold returns HoldFenced or HoldExpired (#831).
//
// Another holder may take the lease over once the database's heartbeat_at is
// StaleAfter old, and heartbeat_at is never earlier than the send of the call
// that wrote it. So the deadline runs from each successful heartbeat's send,
// and each heartbeat's context ends with it: a call stuck on a dead
// connection cannot hold the caller past it. The deadline only schedules the
// stop, measured on the process's monotonic clock: it narrows the window in
// which two holders run, and cannot close it. The old holder's writes still
// go through after a takeover in four cases: a write sent before the stop
// and delivered after it, a pause or suspension of the process, a jump of
// the database's clock, and work the caller keeps doing after Hold returned
// on shutdown, since nothing renews the lease then (#1983). Only the generation in each write fences those, and
// outside metering the loops' writes do not carry it yet (#1982).
func Hold(ctx context.Context, hb Heartbeater, lease *Lease, renewed time.Time, renewDeadline time.Duration,
	tick <-chan time.Time, clock Clock, onError func(error)) HoldEnd {
	for {
		left := renewDeadline - clock.Now().Sub(renewed)
		if left <= 0 {
			return HoldExpired
		}
		select {
		case <-ctx.Done():
			return HoldDone
		case <-clock.After(left):
			return HoldExpired
		case <-tick:
		}
		sent := clock.Now()
		left = renewDeadline - sent.Sub(renewed)
		if left <= 0 {
			return HoldExpired
		}
		hbCtx, cancel := context.WithTimeout(ctx, left)
		err := hb.Heartbeat(hbCtx, lease)
		cancel()
		switch {
		case err == nil:
			renewed = sent
		case errors.Is(err, ErrFenced):
			return HoldFenced
		case ctx.Err() != nil:
			return HoldDone
		case onError != nil:
			onError(err)
		}
	}
}
