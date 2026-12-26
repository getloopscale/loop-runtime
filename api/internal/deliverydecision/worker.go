// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliverydecision ends delivery operations by their decision (#1094, plan section
// 4.4; formal/delivery/ActivationDecision.tla). The worker is the model's activator: on
// every pass it asks for a certification of each environment with an operation in flight
// (Request) and decides on the request it got (Activate). It runs on the background loops'
// leader, so the loops' lease is its lease; correctness never rests on that lease, because
// the decision is one conditional step in the database and an operation ends once however
// many workers decide on it.
//
// An activation records the operation's terminal, deploy.succeeded, in the decision's own
// transaction. A decision that does not certify the revision for a reason the cell
// reported asks the operation's progress deadline, which ends it with deploy.failed once
// the budget ran out (ActivationDecision.tla Fail). A cell not observed or a revision not
// acknowledged leaves the operation in flight, and the next pass asks again.
package deliverydecision

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

const (
	// DefaultInterval is the pause between two passes: well inside the certification's
	// validity (ports.DefaultCertificationValidity) together with the cell's pause between
	// two statuses (10 seconds), so a status read after a request reaches a decision while
	// the request is valid.
	DefaultInterval = 2 * time.Second
	// DefaultBatch is how many environments one read of a pass lists.
	DefaultBatch = 100
	// DefaultCallTimeout bounds the request and the decision of one environment, so an
	// environment whose row is held, or a connection that went silent, holds up only
	// itself: the next pass asks again. A decision cut short before its commit commits
	// nothing; one cut short in its commit may have committed, and the next pass reads which.
	DefaultCallTimeout = 10 * time.Second
	// DefaultConcurrency is how many environments one pass decides at once, so one slow
	// environment does not hold the others past their requests' validity.
	DefaultConcurrency = 8
)

// Store is what the worker needs of the delivery outbox, on the worker pool.
type Store interface {
	// EnvironmentsToDecide lists the serving environments whose operation in flight ends
	// by a decision, in UUID order after after ("" for the first), at most limit.
	EnvironmentsToDecide(ctx context.Context, after string, limit int) ([]string, error)
	RequestCertification(ctx context.Context, environmentUID string) (ports.DeliveryCertificationRequest, error)
	Activate(ctx context.Context, environmentUID, requestID string) (ports.DeliveryDecision, error)
	// FailOnProgressDeadline ends the operation as failed when its progress deadline ran
	// out, or says why not (ports.DeliveryDecisionWithinDeadline and the others).
	FailOnProgressDeadline(ctx context.Context, environmentUID, operationID string) (ports.DeliveryDecision, error)
}

// Worker is the decision worker. Interval, Batch, CallTimeout and Concurrency take their
// defaults when zero.
type Worker struct {
	Store       Store
	Interval    time.Duration
	Batch       int
	CallTimeout time.Duration
	Concurrency int
	Logger      *slog.Logger
}

// Result is what one pass did with one environment: a decision, a reason to wait for a
// later pass with no request asked for, or an error.
type Result struct {
	EnvironmentUID string
	// Decision is the decision taken on the environment's request, when there was one.
	Decision ports.DeliveryDecision
	// Deadline is the progress deadline's answer, when the pass asked it.
	Deadline ports.DeliveryDecision
	// Wait says why no certification was asked for: the operation already ended, the cell
	// has not acknowledged its revision, the cell is not observed, or the environment is
	// recovering from a restore.
	Wait error
	// Err is an error no later pass is expected to clear by itself. The pass logs it at
	// error level.
	Err error
}

// Start runs a pass every Interval until ctx is done.
func (w *Worker) Start(ctx context.Context) {
	tick := time.NewTicker(w.interval())
	defer tick.Stop()
	for {
		results, err := w.Pass(ctx)
		w.log(ctx, results, err)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Pass decides on every environment with an operation in flight once, up to Concurrency
// at a time, each within CallTimeout. It starts no environment after ctx is done, and then
// returns ctx's error; an error listing the environments ends the pass with it.
func (w *Worker) Pass(ctx context.Context) ([]Result, error) {
	batch := w.Batch
	if batch <= 0 {
		batch = DefaultBatch
	}
	var results []Result
	after := ""
	for {
		envs, err := w.Store.EnvironmentsToDecide(ctx, after, batch)
		if err != nil {
			return results, fmt.Errorf("delivery decision: list the environments after %q: %w", after, err)
		}
		results = append(results, w.decideAll(ctx, envs)...)
		if err := ctx.Err(); err != nil || len(envs) < batch {
			return results, err
		}
		after = envs[len(envs)-1]
	}
}

// decideAll decides on envs, up to Concurrency at a time, and returns the results of the
// environments it started, in the order of envs.
func (w *Worker) decideAll(ctx context.Context, envs []string) []Result {
	concurrency := w.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	results := make([]Result, len(envs))
	started := make([]bool, len(envs))
	slots := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, env := range envs {
		select {
		case <-ctx.Done():
		case slots <- struct{}{}:
		}
		if ctx.Err() != nil {
			break
		}
		started[i] = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			results[i] = w.decide(ctx, env)
		}()
	}
	wg.Wait()
	out := results[:0]
	for i, r := range results {
		if started[i] {
			out = append(out, r)
		}
	}
	return out
}

// decide asks for the environment's certification and decides on the request it gets: a
// new one, or the one still current. A request that expired or was superseded is not
// decided on again; the next pass asks for a new one (ActivationDecision.tla AskAgain).
func (w *Worker) decide(ctx context.Context, env string) Result {
	timeout := w.CallTimeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r := Result{EnvironmentUID: env}
	req, err := w.Store.RequestCertification(ctx, env)
	if err != nil {
		if waits(err) {
			r.Wait = err
		} else {
			r.Err = err
		}
		return r
	}
	d, err := w.Store.Activate(ctx, env, req.ID)
	if err != nil {
		if errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
			r.Wait = err
		} else {
			r.Err = err
		}
		return r
	}
	r.Decision = d
	if !asksTheDeadline(d.Outcome) {
		return r
	}
	// The decision did not certify the revision for a reason the cell reported: the
	// operation it named fails when its progress deadline ran out. The database counts the
	// time again under the environment's locks, so a status sent after this decision is
	// part of the judgement, and activation and failure stay two outcomes of one step.
	dl, err := w.Store.FailOnProgressDeadline(ctx, env, d.OperationID)
	if err != nil {
		if errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
			r.Wait = err
		} else {
			r.Err = err
		}
		return r
	}
	r.Deadline = dl
	if dl.Outcome == ports.DeliveryDecisionFailed {
		r.Decision = dl
	}
	return r
}

// asksTheDeadline reports whether a decision leaves the operation in flight for a reason
// the cell reported, so its progress deadline is judged: a component not Ready or judged
// negative, or a request that expired before a status certified it. A terminal decision,
// one on an operation that ended or was replaced, and a cell not observed ask nothing: the
// deadline of a silent cell is not counted (CellDeadlines.tla).
func asksTheDeadline(o ports.DeliveryDecisionOutcome) bool {
	return o == ports.DeliveryDecisionNotReady || o == ports.DeliveryDecisionNegative || o == ports.DeliveryDecisionExpired
}

// waits reports whether a refused request is a state a later pass may find changed.
func waits(err error) bool {
	return errors.Is(err, ports.ErrDeliveryOperationNotInFlight) || errors.Is(err, ports.ErrDeliveryNotAcknowledged) ||
		errors.Is(err, ports.ErrDeliveryObservationUnavailable) || errors.Is(err, ports.ErrDeliveryEnvironmentRecovering)
}

func (w *Worker) interval() time.Duration {
	if w.Interval > 0 {
		return w.Interval
	}
	return DefaultInterval
}

func (w *Worker) log(ctx context.Context, results []Result, err error) {
	if w.Logger == nil {
		return
	}
	for _, r := range results {
		switch {
		case r.Err != nil && ctx.Err() == nil:
			w.Logger.Error("delivery decision failed", "environment_uid", r.EnvironmentUID, "error", r.Err)
		case r.Decision.Outcome == ports.DeliveryDecisionActivated:
			w.Logger.Info("delivery operation activated", "environment_uid", r.EnvironmentUID,
				"operation_id", r.Decision.OperationID, "revision", r.Decision.Revision)
		case r.Decision.Outcome == ports.DeliveryDecisionFailed:
			w.Logger.Warn("delivery operation failed on its progress deadline", "environment_uid", r.EnvironmentUID,
				"operation_id", r.Decision.OperationID, "revision", r.Decision.Revision, "reason", r.Decision.Reason)
		case r.Decision.Outcome != "":
			w.Logger.Debug("delivery decision not taken", "environment_uid", r.EnvironmentUID,
				"operation_id", r.Decision.OperationID, "outcome", r.Decision.Outcome, "reason", r.Decision.Reason)
		}
	}
	if err != nil && ctx.Err() == nil {
		w.Logger.Error("delivery decision pass failed", "error", err)
	}
}
