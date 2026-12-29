// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package webhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// DefaultWorkers is how many deliveries one API pod processes at once. The
// measurement behind the number is in the pull request of #879; in short, a
// push spends its time waiting on GitHub, the object store and the build plane,
// and holds one database connection of the pod's 25 at a time.
const DefaultWorkers = 4

// Config tunes the workers. Zero values take the defaults.
type Config struct {
	// Workers is how many deliveries the pod processes at once.
	Workers int
	// MaxAttempts is how many times a delivery is tried before it is buried.
	MaxAttempts int
	// Lease is how long a claim holds a delivery without renewal; the worker
	// renews it every Lease/3 while the delivery runs, so a pod that dies
	// leaves the delivery to another worker within one Lease.
	Lease time.Duration
	// PollEvery is how often an idle worker looks for a due delivery it was not
	// woken for: a retry coming due, one another pod accepted, an expired lease.
	PollEvery time.Duration
	// RetryBase and RetryMax bound the backoff between attempts.
	RetryBase time.Duration
	RetryMax  time.Duration
	// CountEvery is how often the inbox gauges are refreshed.
	CountEvery time.Duration
	// Now is the clock (tests).
	Now func() time.Time
}

func (c Config) withDefaults() Config {
	if c.Workers <= 0 {
		c.Workers = DefaultWorkers
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 5
	}
	if c.Lease <= 0 {
		c.Lease = time.Minute
	}
	if c.PollEvery <= 0 {
		c.PollEvery = 5 * time.Second
	}
	if c.RetryBase <= 0 {
		c.RetryBase = 30 * time.Second
	}
	if c.RetryMax <= 0 {
		c.RetryMax = 15 * time.Minute
	}
	if c.CountEvery <= 0 {
		c.CountEvery = 30 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// Start runs the workers and the gauge refresh until the server's lifetime
// ends. A second call does nothing.
func (h *Handler) Start() {
	h.started.Do(func() {
		h.running.Add(h.cfg.Workers + 1)
		for i := range h.cfg.Workers {
			go func() {
				defer h.running.Done()
				h.work(h.logger.With("webhook_worker", i))
			}()
		}
		go func() {
			defer h.running.Done()
			h.count()
		}()
	})
}

// Wait blocks until the workers started by Start have stopped, the delivery each
// was running recorded: the server waits for it before it closes the database.
func (h *Handler) Wait() {
	h.running.Wait()
}

// signal wakes one idle worker, if any is idle; a busy pool finds the delivery
// when a worker frees up.
func (h *Handler) signal() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *Handler) work(log *slog.Logger) {
	for h.lifetime.Err() == nil {
		if n, err := h.inbox.Supersede(h.lifetime); err != nil {
			if h.lifetime.Err() == nil {
				log.Error("webhook: supersede older deliveries failed", "error", err)
			}
		} else if n > 0 {
			log.Info("webhook: deliveries superseded by a later one of their subject", "count", n)
			metrics.GitHubWebhookInboxOutcomes.WithLabelValues("superseded").Add(float64(n))
		}
		// The lease is counted from before the claim: the database starts it
		// during the statement, so it ends no later than this.
		claimedAt := h.cfg.Now()
		d, err := h.inbox.Claim(h.lifetime, h.cfg.Lease)
		if err != nil {
			if h.lifetime.Err() == nil {
				log.Error("webhook: claim a delivery failed", "error", err)
			}
			h.idle()
			continue
		}
		if d == nil {
			h.idle()
			continue
		}
		heldUntil := claimedAt.Add(h.cfg.Lease)
		if confirmed, err := h.inbox.Confirm(h.lifetime, *d); err != nil || !confirmed || !h.cfg.Now().Before(heldUntil.Add(-h.leaseMargin())) {
			// The claim crossed another of the subject, or is no longer this
			// worker's: give it back, uncounted, and let the inbox order them.
			// Release names the token, so a claim another worker took is left alone.
			// So is a claim confirmed too late to run before its lease ends.
			if err != nil && h.lifetime.Err() == nil {
				log.Error("webhook: check the claim of a delivery failed", "delivery_id", d.ID, "error", err)
			}
			h.giveBack(log, *d)
			h.idle()
			continue
		}
		h.process(log.With("delivery_id", d.ID, "event", d.EventType, "correlation_id", d.ID, "attempt", d.Attempts), *d, heldUntil)
	}
}

// giveBack releases a claimed delivery that was not run.
func (h *Handler) giveBack(log *slog.Logger, d ports.WebhookDelivery) {
	finish, done := context.WithTimeout(context.WithoutCancel(h.lifetime), 10*time.Second)
	defer done()
	if _, err := h.inbox.Release(finish, d); err != nil {
		log.Error("webhook: give back a delivery failed; it is claimed again after its lease", "delivery_id", d.ID, "error", err)
	}
}

// idle waits for a wake-up, the poll interval or the end of the server.
func (h *Handler) idle() {
	t := time.NewTimer(h.cfg.PollEvery)
	defer t.Stop()
	select {
	case <-h.wake:
	case <-t.C:
	case <-h.lifetime.Done():
	}
}

// process runs one claimed delivery and records how it ended. The lease is
// renewed while the handler runs; a lost lease cancels the attempt, since
// another worker owns the delivery now.
func (h *Handler) process(log *slog.Logger, d ports.WebhookDelivery, heldUntil time.Time) {
	ctx, cancel := context.WithTimeout(withDelivery(h.lifetime, d), dispatchTimeout)
	defer cancel()
	lost := make(chan struct{})
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		h.renew(ctx, cancel, log, d, heldUntil, lost)
	}()

	start := h.cfg.Now()
	var err error
	if d.Attempts > h.cfg.MaxAttempts {
		// Every attempt so far ended with no outcome recorded: the pod died in it, or
		// the inbox refused the outcome. The attempt limit holds all the same.
		err = fmt.Errorf("%w: %d attempts ended with no outcome recorded", errExhausted, d.Attempts-1)
	} else {
		err = h.dispatchRecovered(ctx, log, d)
	}
	cancel()
	<-renewed

	// The outcome is written even when the server is stopping: a short context
	// of its own, so a delivery is never left held for a whole lease.
	finish, done := context.WithTimeout(context.WithoutCancel(h.lifetime), 10*time.Second)
	defer done()
	select {
	case <-lost:
		log.Warn("webhook: the lease of the delivery was lost; another worker has it")
		metrics.GitHubWebhookInboxOutcomes.WithLabelValues("lease_lost").Inc()
		return
	default:
	}
	var (
		outcome string
		held    bool
		werr    error
	)
	switch {
	case err == nil:
		outcome = "completed"
		held, werr = h.inbox.Complete(finish, d)
	case h.lifetime.Err() != nil:
		outcome = "released"
		held, werr = h.inbox.Release(finish, d)
	case errors.Is(err, errUndecodable) || errors.Is(err, errPanicked) || errors.Is(err, errExhausted) || d.Attempts >= h.cfg.MaxAttempts:
		outcome = "dead"
		held, werr = h.inbox.Bury(finish, d, err.Error())
	default:
		outcome = "retried"
		held, werr = h.inbox.Retry(finish, d, h.cfg.Now().Add(h.backoff(d.Attempts)), err.Error())
	}
	switch {
	case werr != nil:
		log.Error("webhook: record the outcome of the delivery failed; it runs again after its lease", "outcome", outcome, "error", werr)
		metrics.GitHubWebhookInboxOutcomes.WithLabelValues("unrecorded").Inc()
	case !held:
		log.Warn("webhook: the lease of the delivery was lost before its outcome was recorded", "outcome", outcome)
		metrics.GitHubWebhookInboxOutcomes.WithLabelValues("lease_lost").Inc()
	default:
		metrics.GitHubWebhookInboxOutcomes.WithLabelValues(outcome).Inc()
		attrs := []any{"outcome", outcome, "duration", h.cfg.Now().Sub(start)}
		if err != nil {
			attrs = append(attrs, "error", err)
		}
		if outcome == "dead" || outcome == "retried" {
			log.Error("webhook: delivery failed", attrs...)
		} else {
			log.Info("webhook: delivery processed", attrs...)
		}
	}
}

// renew extends the lease every Lease/3 until ctx ends. A renewal the inbox
// refuses means the claim is gone: the attempt is cancelled. So does a lease
// not renewed by a margin before it ends, whether the renewal failed or is still
// waiting on the database, since another worker may claim the delivery from
// then on. heldUntil is when the claim's lease ends at the latest.
func (h *Handler) renew(ctx context.Context, cancel context.CancelFunc, log *slog.Logger, d ports.WebhookDelivery, heldUntil time.Time, lost chan<- struct{}) {
	every := h.cfg.Lease / 3
	margin := h.leaseMargin()
	stop := func(reason string, err error) {
		log.Error("webhook: "+reason+"; the attempt stops", "error", err)
		close(lost)
		cancel()
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		stopAt := heldUntil.Add(-margin)
		deadline := time.NewTimer(stopAt.Sub(h.cfg.Now()))
		select {
		case <-ctx.Done():
			deadline.Stop()
			return
		case <-deadline.C:
			stop("the lease of the delivery was not renewed before it ends", nil)
			return
		case <-t.C:
			deadline.Stop()
		}
		renewedAt := h.cfg.Now()
		held, ok, err := h.extendBy(ctx, d, stopAt)
		if !ok {
			stop("the lease of the delivery was not renewed before it ends", err)
			return
		}
		switch {
		case ctx.Err() != nil:
			return
		case err != nil && !h.cfg.Now().Add(every).Before(stopAt):
			stop("the lease of the delivery could not be renewed before it ends", err)
			return
		case err != nil:
			log.Warn("webhook: renew the lease of the delivery failed", "error", err)
		case !held:
			close(lost)
			cancel()
			return
		default:
			heldUntil = renewedAt.Add(h.cfg.Lease)
		}
	}
}

// leaseMargin is how long before its lease ends an attempt stops when the lease
// was not renewed: a sixth of the lease.
func (h *Handler) leaseMargin() time.Duration {
	return h.cfg.Lease / 6
}

// extendBy renews the lease of d, waiting for the inbox until stopAt at most.
// ok is false when the renewal had not returned by then: a call stuck on the
// database must not keep the attempt running past its lease, whether or not
// the store gives up on its context.
func (h *Handler) extendBy(ctx context.Context, d ports.WebhookDelivery, stopAt time.Time) (held, ok bool, err error) {
	extendCtx, cancel := context.WithDeadline(ctx, stopAt)
	defer cancel()
	type result struct {
		held bool
		err  error
	}
	done := make(chan result, 1)
	go func() {
		held, err := h.inbox.Extend(extendCtx, d, h.cfg.Lease)
		done <- result{held, err}
	}()
	timer := time.NewTimer(stopAt.Sub(h.cfg.Now()))
	defer timer.Stop()
	select {
	case r := <-done:
		return r.held, true, r.err
	case <-timer.C:
		return false, false, context.DeadlineExceeded
	}
}

// dispatchRecovered runs the delivery's callback and turns a panic into an
// error that buries the delivery: the same payload would panic on every attempt,
// and on every pod that claimed it.
func (h *Handler) dispatchRecovered(ctx context.Context, log *slog.Logger, d ports.WebhookDelivery) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("webhook: the delivery's handler panicked", "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("%w: %v", errPanicked, r)
		}
	}()
	return h.dispatch(ctx, d.EventType, d.Payload)
}

var (
	// errPanicked is a delivery whose handler panicked.
	errPanicked = errors.New("the delivery's handler panicked")
	// errExhausted is a delivery claimed past MaxAttempts.
	errExhausted = errors.New("the delivery ran out of attempts")
)

type deliveryKey struct{}

// withDelivery puts the claimed delivery in ctx, for DeliveryAttempt.
func withDelivery(ctx context.Context, d ports.WebhookDelivery) context.Context {
	return context.WithValue(ctx, deliveryKey{}, d)
}

// ContextForAttempt is ctx as a handler sees it on the given attempt of a
// delivery: for the tests of handlers that act on DeliveryAttempt.
func ContextForAttempt(ctx context.Context, attempt int) context.Context {
	return withDelivery(ctx, ports.WebhookDelivery{Attempts: attempt})
}

// DeliveryAttempt is the attempt the inbox counts for the delivery being
// processed under ctx, 1 for the first; 0 outside a delivery. A handler whose
// action a later event may have replaced checks whether it still stands.
func DeliveryAttempt(ctx context.Context) int {
	d, _ := ctx.Value(deliveryKey{}).(ports.WebhookDelivery)
	return d.Attempts
}

// backoff is the wait before attempt n+1: RetryBase doubled per attempt, up to
// RetryMax.
func (h *Handler) backoff(attempts int) time.Duration {
	wait := h.cfg.RetryBase
	for i := 1; i < attempts && wait < h.cfg.RetryMax; i++ {
		wait *= 2
	}
	return min(wait, h.cfg.RetryMax)
}

// count refreshes the inbox gauges. Every pod reports the same table, so the
// alerts take the max across pods.
func (h *Handler) count() {
	t := time.NewTicker(h.cfg.CountEvery)
	defer t.Stop()
	for {
		c, err := h.inbox.Counts(h.lifetime)
		if err == nil {
			metrics.GitHubWebhookInboxPending.Set(float64(c.Pending))
			metrics.GitHubWebhookInboxDead.Set(float64(c.Dead))
			metrics.GitHubWebhookInboxOldestPending.Set(c.OldestPending.Seconds())
		} else if h.lifetime.Err() == nil {
			h.logger.Warn("webhook: count the inbox failed", "error", err)
		}
		select {
		case <-h.lifetime.Done():
			return
		case <-t.C:
		}
	}
}
