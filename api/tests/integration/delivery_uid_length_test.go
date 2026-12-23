// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// A UID the outbox binds can always be retired later: a UID of 128 bytes is bound and
// then retired by a rebinding, and a longer one is refused as malformed when it is first
// acknowledged or reported, before it could be bound and never retired (the key of the
// retired UIDs holds the UID, and a B-tree key is at most 2704 bytes).
func TestDeliveryBoundUIDCanAlwaysBeRetired(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "uid-length", "cell-0")
	longest := strings.Repeat("u", 128)
	op1, op2 := uuid.NewString(), uuid.NewString()
	held := f.deliver(t, env, op1, "a")
	for name, mutate := range map[string]func(*ports.DeliveryAck){
		"UID":          func(a *ports.DeliveryAck) { a.ResourceUID = longest + "u" },
		"replaced UID": func(a *ports.DeliveryAck) { a.ReplacesUID = longest + "u" },
	} {
		ack := ackOf(held, longest, 1)
		mutate(&ack)
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryInvalidRequest) || !strings.Contains(err.Error(), "above 128 bytes") {
			t.Fatalf("acknowledgement with a %s of 129 bytes: %v, want ErrDeliveryInvalidRequest", name, err)
		}
	}
	st := statusOf(env, longest+"u", 1, 1, true)
	if err := f.dispatch.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("status of a UID of 129 bytes: %v, want ErrDeliveryInvalidRequest", err)
	}
	f.acknowledge(t, ackOf(held, longest, 1))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, op2, "b"), "uid-2", 1)
	rebind.ReplacesUID = longest
	f.acknowledge(t, rebind)
	if cs := f.cellState(t, env); cs.BoundUID != "uid-2" {
		t.Fatalf("bound UID = %s, want uid-2 after the 128-byte UID was retired", cs.BoundUID)
	}
}

// Called directly, the acknowledgement function cannot bind a UID above 128 bytes: the
// tables refuse it (migration 000095), and nothing changes.
func TestDeliveryTablesRefuseAResourceUIDAbove128Bytes(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "uid-length-direct", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	before := f.deliveryTenantRows(t, doutTenant)
	_, err := f.worker.Exec(context.Background(), `SELECT delivery_acknowledge_command('cell-0', $1::uuid, $2::uuid, $3, 1, $4, NULL)`,
		held.ID, held.ClaimID, strings.Repeat("u", 129), held.SnapshotDigest)
	if !isDeliverySQLState(err, "23514") {
		t.Fatalf("direct acknowledgement of a 129-byte UID: %v, want a check violation", err)
	}
	if after := f.deliveryTenantRows(t, doutTenant); after != before {
		t.Fatal("the refused acknowledgement changed the outbox")
	}
}

// migrationStatements reads a migration and drops its BEGIN and COMMIT, so a test runs it
// inside a transaction it rolls back.
func migrationStatements(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "db", "migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "BEGIN;" && trimmed != "COMMIT;" {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// A database that holds a UID above 128 bytes, acknowledged before the bound, still
// migrates: 000095 bounds every new write and leaves the rows it finds. The migrations
// run as the schema's owner, in a transaction the test rolls back.
func TestDeliveryUIDBoundMigratesADatabaseWithALongerUID(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "uid-length-legacy", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	tx, _ := f.beginAdmin(t)
	ctx := context.Background()
	// The database before 000095 knew none of the later delivery migrations either.
	for _, down := range []string{"000098_delivery_worker_single_call.down.sql", "000095_delivery_resource_uid_length.down.sql"} {
		if _, err := tx.Exec(ctx, migrationStatements(t, down)); err != nil {
			t.Fatalf("roll back %s: %v", down, err)
		}
	}
	// The functions serve the worker role only: the acknowledgement runs as it, inside the
	// same transaction.
	var worker string
	if err := f.worker.QueryRow(ctx, `SELECT session_user`).Scan(&worker); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('session_authorization', $1, true)`, worker); err != nil {
		t.Fatalf("act as %s: %v", worker, err)
	}
	var outcome string
	if err := tx.QueryRow(ctx, `SELECT delivery_acknowledge_command('cell-0', $1::uuid, $2::uuid, $3, 1, $4, NULL)`,
		held.ID, held.ClaimID, strings.Repeat("u", 129), held.SnapshotDigest).Scan(&outcome); err != nil || outcome != "acknowledged" {
		t.Fatalf("acknowledge a 129-byte UID before 000095: %s, %v", outcome, err)
	}
	if _, err := tx.Exec(ctx, `RESET SESSION AUTHORIZATION`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, migrationStatements(t, "000095_delivery_resource_uid_length.up.sql")); err != nil {
		t.Fatalf("000095 over a 129-byte UID: %v", err)
	}
	var bounded int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname LIKE 'delivery_%_uid_length'`).Scan(&bounded); err != nil || bounded != 5 {
		t.Fatalf("UID bounds after 000095: %d, %v, want 5", bounded, err)
	}
}
