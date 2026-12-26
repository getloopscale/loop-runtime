// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"strings"
	"testing"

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
