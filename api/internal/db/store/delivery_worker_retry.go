// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// How a delivery transaction that may end or settle an operation is run and repeated
// (#1615). The transaction runs under READ COMMITTED, whatever the session's default: the
// terminal transitions read the environment under its lock and refuse an older snapshot
// (LD035 from migration 000113). It is repeated whole, with a bounded backoff and at most
// DeliveryWorkerAttempts times, on three refusals only, each raised before the commit, so
// the attempt that got it changed nothing:
//   - 40001, a serialization failure;
//   - 40P01, a deadlock;
//   - 23514 from delivery_environments_pending_behind_inflight, which a function body
//     compiled before migration 000113 gets when it would free an environment while an
//     operation waits; the next transaction compiles the current body.
// Any other error, another 23514 included, is returned at once: it is a bug or a refusal
// that the same call gets again. An error the database did not answer (a lost connection,
// a cancelled context) is never repeated either, because a commit may have happened; the
// caller reads afterwards what did.

// DeliveryWorkerAttempts is the most attempts one worker transaction gets.
const DeliveryWorkerAttempts = 5

// pendingBehindInFlight is the check of migration 000113 that a pending operation waits
// behind the operation in flight.
const pendingBehindInFlight = "delivery_environments_pending_behind_inflight"

// deliveryWorkerBackoffCap bounds the wait before one repetition.
const deliveryWorkerBackoffCap = 200 * time.Millisecond

// repeatableDeliveryRefusal reports whether err is one of the three refusals a worker
// transaction is repeated on.
func repeatableDeliveryRefusal(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "40001", "40P01":
		return true
	case "23514":
		return pgErr.ConstraintName == pendingBehindInFlight
	}
	return false
}

// deliveryWorkerBackoff is the wait before the repetition that follows attempt: full
// jitter over 10 ms doubled per attempt, at most deliveryWorkerBackoffCap, so workers that
// collided do not collide again in step.
func deliveryWorkerBackoff(attempt int) time.Duration {
	ceiling := min(10*time.Millisecond<<(attempt-1), deliveryWorkerBackoffCap)
	return rand.N(ceiling) + time.Millisecond //nolint:gosec // jitter, not a secret
}

// InDeliveryWorkerTransaction runs call alone in a READ COMMITTED transaction of its own
// on pool and commits it, repeating the whole transaction on a repeatable refusal.
func InDeliveryWorkerTransaction[T any](ctx context.Context, pool *pgxpool.Pool, call func(pgx.Tx) (T, error)) (T, error) {
	var zero T
	for attempt := 1; ; attempt++ {
		v, err := deliveryWorkerTransactionOnce(ctx, pool, call)
		if err == nil {
			return v, nil
		}
		if !repeatableDeliveryRefusal(err) {
			return zero, err
		}
		if attempt == DeliveryWorkerAttempts {
			return zero, fmt.Errorf("refused %d times in a row: %w", attempt, err)
		}
		wait := time.NewTimer(deliveryWorkerBackoff(attempt))
		select {
		case <-ctx.Done():
			wait.Stop()
			return zero, fmt.Errorf("%w, after a refusal it would have repeated: %w", ctx.Err(), err)
		case <-wait.C:
		}
	}
}

func deliveryWorkerTransactionOnce[T any](ctx context.Context, pool *pgxpool.Pool, call func(pgx.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return zero, err
	}
	v, err := call(tx)
	if err != nil {
		// The rollback runs even when ctx is done: on a connection the cancellation closed,
		// it fails at once, and the transaction ends with the connection.
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if rbErr := tx.Rollback(rollback); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			return zero, errors.Join(err, fmt.Errorf("rollback: %w", rbErr))
		}
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, fmt.Errorf("commit: %w", err)
	}
	return v, nil
}
