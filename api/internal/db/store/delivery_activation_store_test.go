// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// An outbox with no announcer would activate deploys that no stream ever hears of: it
// refuses to decide, before it opens a transaction. The pool points at no database, so a
// decision that went on would fail on the connection instead.
func TestActivateRefusesToDecideWithoutAnAnnouncer(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://worker@127.0.0.1:1/loop_runtime")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	o := &PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: pool}}
	_, err = o.Activate(context.Background(), "0a000000-0000-4000-8000-000000000001", "0a000000-0000-4000-8000-000000000002")
	if err == nil || !strings.Contains(err.Error(), "no announcer") {
		t.Fatalf("Activate without an announcer = %v, want the refusal", err)
	}
}

// A consume whose bounds it could not keep refuses before it claims: the pool points at no
// database, so a claim that went on would fail on the connection, not on the refusal.
func TestAConsumeRefusesBoundsItCannotKeep(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://worker@127.0.0.1:1/loop_runtime")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := &PostgresDeliveryActivationEffects{DB: &db.PgxAdapter{Pool: pool}}
	noop := func(DeliveryActivationEffect) {}
	for _, tc := range []struct {
		name                 string
		batch                int
		lease, deleteTimeout time.Duration
		want                 string
	}{
		{"no batch", 0, time.Minute, time.Second, "a batch of 0"},
		{"too large a batch", 1001, time.Minute, time.Second, "a batch of 1001"},
		{"too short a lease", 1, 500 * time.Millisecond, 100 * time.Millisecond, "a lease of 500ms"},
		{"too long a lease", 1, 2 * time.Hour, time.Second, "a lease of 2h0m0s"},
		{"no delete timeout", 1, time.Minute, 0, "a delete timeout of 0s"},
		{"a delete timeout the lease does not outlast", 1, time.Minute, time.Minute, "a delete timeout of 1m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := q.Consume(context.Background(), tc.batch, tc.lease, tc.deleteTimeout, noop, noop)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Consume = %v, want the refusal %q", err, tc.want)
			}
		})
	}
}
