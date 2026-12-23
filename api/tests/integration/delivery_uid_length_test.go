// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// A UID the outbox binds can always be retired later: a resource and a record UID of 128
// bytes are bound and then retired by a rebinding, and a longer one is refused as malformed
// when it is first acknowledged or reported, before it could be bound and never retired
// (the keys of the retired UIDs and records hold the UID, and a B-tree key is at most 2704
// bytes).
func TestDeliveryBoundUIDCanAlwaysBeRetired(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "uid-length", "cell-0")
	longest := strings.Repeat("u", 128)
	op1, op2 := uuid.NewString(), uuid.NewString()
	held := f.deliver(t, env, op1, "a")
	for name, mutate := range map[string]func(*ports.DeliveryAck){
		"UID":        func(a *ports.DeliveryAck) { a.ResourceUID = longest + "u" },
		"record UID": func(a *ports.DeliveryAck) { a.RecordUID = longest + "u" },
	} {
		ack := ackPair(held, longest, longest, 1)
		mutate(&ack)
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryInvalidRequest) || !strings.Contains(err.Error(), "a UID is above 128 bytes") {
			t.Fatalf("acknowledgement with a %s of 129 bytes: %v, want ErrDeliveryInvalidRequest before any statement", name, err)
		}
	}
	st := statusOf(env, longest+"u", 1, 1, true)
	if err := f.dispatch.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryInvalidRequest) || !strings.Contains(err.Error(), "a UID is above 128 bytes") {
		t.Fatalf("status of a UID of 129 bytes: %v, want ErrDeliveryInvalidRequest before any statement", err)
	}
	st = statusOf(env, "uid-1", 1, 1, true)
	st.RecordUID = longest + "u"
	if err := f.dispatch.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryInvalidRequest) || !strings.Contains(err.Error(), "a UID is above 128 bytes") {
		t.Fatalf("status of a record UID of 129 bytes: %v, want ErrDeliveryInvalidRequest before any statement", err)
	}
	f.acknowledge(t, ackPair(held, longest, longest, 1))
	f.settle(t, doutTenant, env, op1)
	f.acknowledge(t, ackPair(f.deliver(t, env, op2, "b"), "uid-2", "rec-2", 1))
	if cs := f.cellState(t, env); cs.BoundUID != "uid-2" || cs.BoundRecordUID != "rec-2" {
		t.Fatalf("cell state = %+v, want uid-2 and rec-2 after the 128-byte UIDs were retired", cs)
	}
	if u, r := f.retiredUIDs(t, env), f.retiredRecords(t, env); len(u) != 1 || u[0] != longest || len(r) != 1 || r[0] != longest {
		t.Fatalf("retired %v and %v, want the 128-byte UID and record", u, r)
	}
}

// The tables refuse a UID above 128 bytes (migrations 000095 and 000099) even from the
// schema's owner, under the functions' own refusal, and nothing changes.
func TestDeliveryTablesRefuseAResourceUIDAbove128Bytes(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "uid-length-direct", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(held, "uid-1", 1))
	before := f.deliveryTenantRows(t, doutTenant)
	long := strings.Repeat("u", 129)
	for name, q := range map[string]string{
		"bound UID":       `UPDATE delivery_cell_states SET bound_uid = $2 WHERE environment_uid = $1`,
		"bound record":    `UPDATE delivery_cell_states SET bound_record_uid = $2 WHERE environment_uid = $1`,
		"retired UID":     `INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid) SELECT $1, 'cell-0', tenant_id, $2 FROM delivery_environments WHERE environment_uid = $1`,
		"retired record":  `INSERT INTO delivery_retired_records (environment_uid, cell_id, tenant_id, record_uid) SELECT $1, 'cell-0', tenant_id, $2 FROM delivery_environments WHERE environment_uid = $1`,
		"acked record":    `UPDATE delivery_commands SET acked_record_uid = $2 WHERE environment_uid = $1 AND state = 'acknowledged'`,
		"rebind's target": `INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest, target_resource_uid, target_record_uid) SELECT tenant_id, environment_uid, cell_id, placement_epoch, revision, cell_id, 'rebind', snapshot_digest, $2, 'rec-1' FROM delivery_revisions WHERE environment_uid = $1`,
		"rebind's record": `INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest, target_resource_uid, target_record_uid) SELECT tenant_id, environment_uid, cell_id, placement_epoch, revision, cell_id, 'rebind', snapshot_digest, 'uid-1', $2 FROM delivery_revisions WHERE environment_uid = $1`,
	} {
		if err := f.execAsOwnerRolledBack(t, q, env.UID, long); !isDeliverySQLState(err, "23514") {
			t.Errorf("a %s of 129 bytes as the owner: %v, want a check violation", name, err)
		}
	}
	_, err := f.worker.Exec(context.Background(), `SELECT delivery_acknowledge_command('cell-0', $1::uuid, $2::uuid, $3, $4, 1, $5)`,
		held.ID, held.ClaimID, long, testRecord, held.SnapshotDigest)
	if !isDeliverySQLState(err, "LD006") {
		t.Fatalf("direct acknowledgement of a 129-byte UID: %v, want LD006", err)
	}
	if after := f.deliveryTenantRows(t, doutTenant); after != before {
		t.Fatal("the refused acknowledgement changed the outbox")
	}
}

// migrationStatements reads a migration and drops its BEGIN and COMMIT, so a test runs it
// inside a transaction it rolls back.
// migrationsDownAbove names the down files of every migration numbered above n, newest
// first: what a test that rolls back to migration n runs before it.
func migrationsDownAbove(t *testing.T, n int) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join("..", "..", "internal", "db", "migrations", "*.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	var above []string
	for _, path := range names {
		base := filepath.Base(path)
		number, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			t.Fatalf("migration %s has no number: %v", base, err)
		}
		if number > n {
			above = append(above, base)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(above)))
	return above
}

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
	for _, down := range []string{"000099_delivery_status_binding.down.sql", "000098_delivery_worker_single_call.down.sql",
		"000095_delivery_resource_uid_length.down.sql"} {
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
