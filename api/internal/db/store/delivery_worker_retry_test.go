// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// #1615: a worker transaction is repeated on 40001, 40P01 and the pending check's 23514,
// and on nothing else, wrapped or not.
func TestADeliveryWorkerTransactionRepeatsOnlyTheTransientRefusals(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"serialization failure", &pgconn.PgError{Code: "40001"}, true},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, true},
		{"the pending check", &pgconn.PgError{Code: "23514", ConstraintName: "delivery_environments_pending_behind_inflight"}, true},
		{"the pending check, wrapped", fmt.Errorf("commit: %w", &pgconn.PgError{Code: "23514", ConstraintName: "delivery_environments_pending_behind_inflight"}), true},
		{"another check", &pgconn.PgError{Code: "23514", ConstraintName: "delivery_revisions_component_bound"}, false},
		{"a check without a constraint", &pgconn.PgError{Code: "23514"}, false},
		{"a unique violation", &pgconn.PgError{Code: "23505"}, false},
		{"a lock not available", &pgconn.PgError{Code: "55P03"}, false},
		{"a function's refusal", &pgconn.PgError{Code: "LD020"}, false},
		{"not a database error", errors.New("connection reset"), false},
	} {
		if got := repeatableDeliveryRefusal(c.err); got != c.want {
			t.Errorf("%s: repeatable = %v, want %v", c.name, got, c.want)
		}
	}
}

// The wait before a repetition is positive, grows with the attempt and never passes the cap.
func TestADeliveryWorkerRepetitionWaitsABoundedTime(t *testing.T) {
	for attempt := 1; attempt < DeliveryWorkerAttempts*4; attempt++ {
		ceiling := min(10*time.Millisecond<<(attempt-1), deliveryWorkerBackoffCap) + time.Millisecond
		for range 200 {
			if got := deliveryWorkerBackoff(attempt); got <= 0 || got > ceiling {
				t.Fatalf("wait before the repetition after attempt %d = %s, want in (0, %s]", attempt, got, ceiling)
			}
		}
	}
}

// The pending check a worker repeats on is not a malformed request when its attempts run
// out; another check is.
func TestThePendingCheckIsNotAMalformedRequest(t *testing.T) {
	pending := deliveryError("decide", &pgconn.PgError{Code: "23514", ConstraintName: pendingBehindInFlight})
	if errors.Is(pending, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("pending check = %v, want it not malformed", pending)
	}
	other := deliveryError("decide", &pgconn.PgError{Code: "23514", ConstraintName: "x"})
	if !errors.Is(other, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("another check = %v, want it malformed", other)
	}
}
