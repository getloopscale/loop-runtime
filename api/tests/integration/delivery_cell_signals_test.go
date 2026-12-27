// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// What the outbox shows of each cell's delivery (migration 000122, #1395), read as the
// background loops read it: on the worker pool, across tenants, on the database's clock.

// signalOf reads the signals on the worker pool and returns the cell's.
func (f deliveryOutboxFixture) signalOf(t *testing.T, cell string) ports.DeliveryCellSignal {
	t.Helper()
	all, err := f.dispatch.CellSignals(context.Background())
	if err != nil {
		t.Fatalf("read the cells' signals: %v", err)
	}
	for _, s := range all {
		if s.CellID == cell {
			return s
		}
	}
	t.Fatalf("no signals for %s in %+v", cell, all)
	return ports.DeliveryCellSignal{}
}

// dbNow is the database's clock.
func (f deliveryOutboxFixture) dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := f.admin.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// Every claim records when the cell's agent asked, a claim that takes nothing too: an idle
// cell and a cell whose agent stopped asking only differ by it.
func TestDeliveryEveryClaimRecordsWhenTheCellAsked(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	before := f.dbNow(t)
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("claimed %+v from a cell with nothing due", got)
	}
	first := f.signalOf(t, "cell-0").LastClaimAt
	if first.Before(before) || first.After(f.dbNow(t)) {
		t.Fatalf("last claim at %s, want the claim's time, after %s", first, before)
	}
	f.claim(t, "cell-0")
	if second := f.signalOf(t, "cell-0").LastClaimAt; !second.After(first) {
		t.Fatalf("a second claim left the time at %s, first was %s", second, first)
	}
}

// A claim time never moves back, whatever order two claims of the cell commit in.
func TestDeliveryClaimTimeNeverMovesBack(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	f.claim(t, "cell-0")
	ahead := f.dbNow(t).Add(time.Hour)
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_cell_claims SET last_claim_at = $1 WHERE cell_id = 'cell-0'`, ahead); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.admin.Exec(context.Background(), `UPDATE delivery_cell_claims SET last_claim_at = clock_timestamp() WHERE cell_id = 'cell-0'`)
	})
	f.claim(t, "cell-0")
	if got := f.signalOf(t, "cell-0").LastClaimAt; !got.Equal(ahead) {
		t.Fatalf("last claim at %s after an earlier claim, want it kept at %s", got, ahead)
	}
}

// A cell registered after the migration records its claims too: its row comes with it,
// so a claim only ever updates and never inserts behind another dispatcher of the cell.
func TestDeliveryANewCellRecordsItsClaims(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	const cell = "cell-signals-new"
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `INSERT INTO cells (cell_id, display_name, status) VALUES ($1, 'signals', 'active')`, cell); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.admin.Exec(ctx, `DELETE FROM cells WHERE cell_id = $1`, cell) })
	if s := f.signalOf(t, cell); !s.LastClaimAt.IsZero() {
		t.Fatalf("a cell that never claimed has a claim time %s", s.LastClaimAt)
	}
	f.claim(t, cell)
	if s := f.signalOf(t, cell); s.LastClaimAt.IsZero() {
		t.Fatal("the new cell's claim recorded no time")
	}
	if _, err := f.admin.Exec(ctx, `DELETE FROM cells WHERE cell_id = $1`, cell); err != nil {
		t.Fatalf("a cell with a claim time cannot be removed: %v", err)
	}
}

// Migration 000122 goes down and up again. The down gives delivery_claim_commands the
// definition it had before, that of 000098, its latest one, whole: body, SECURITY DEFINER,
// search_path and grants. It changes no other delivery function, and drops the table, its
// trigger and the trigger's function.
func TestDeliveryCellClaimsRollbackRestoresTheClaimFunctionOf000098(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	ctx := context.Background()
	tx, _ := f.beginAdmin(t)
	exec := func(what, sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	const claim = "delivery_claim_commands(text,double precision,integer)"
	const register = "delivery_cell_claims_register()"
	before := deliveryFunctionDefinitions(t, tx)
	if _, ok := before[register]; !ok {
		t.Fatalf("000122 is not applied: no %s", register)
	}
	exec("roll back 000122", migrationStatements(t, "000122_delivery_cell_claims.down.sql"))
	restored := deliveryFunctionDefinitions(t, tx)
	if _, ok := restored[register]; ok {
		t.Errorf("the rollback of 000122 left %s", register)
	}
	for name, def := range before {
		if name == register {
			continue
		}
		got, ok := restored[name]
		switch {
		case !ok:
			t.Errorf("the rollback of 000122 left no %s", name)
		case grantsOf(got) != grantsOf(def):
			t.Errorf("the rollback of 000122 changed the grants of %s: %s, before %s", name, grantsOf(got), grantsOf(def))
		case name != claim && got != def:
			t.Errorf("the rollback of 000122 changed %s:\n got %s\nwant %s", name, got, def)
		}
	}
	for name := range restored {
		if _, ok := before[name]; !ok {
			t.Errorf("the rollback of 000122 created %s", name)
		}
	}
	var left int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname = 'delivery_cell_claims'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("the rollback left %d tables delivery_cell_claims, %v", left, err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname = 'delivery_cell_claims_register'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("the rollback left %d triggers delivery_cell_claims_register, %v", left, err)
	}
	// The reference: 000098's definition of the claim, run over the restored one, which
	// keeps the grants in place.
	exec("000098's claim", claimDefinitionOf(t, "000098_delivery_worker_single_call.up.sql"))
	if want := deliveryFunctionDefinitions(t, tx)[claim]; restored[claim] != want {
		t.Errorf("the rollback of 000122 restored %s unlike 000098:\n got %s\nwant %s", claim, restored[claim], want)
	}
	exec("000122 again after its rollback", migrationStatements(t, "000122_delivery_cell_claims.up.sql"))
	var rows, cells int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM delivery_cell_claims), (SELECT count(*) FROM cells)`).Scan(&rows, &cells); err != nil {
		t.Fatal(err)
	}
	if rows != cells {
		t.Fatalf("000122 gave %d of %d registered cells a row", rows, cells)
	}
}

// claimDefinitionOf is the statement of migration name that defines delivery_claim_commands.
func claimDefinitionOf(t *testing.T, name string) string {
	t.Helper()
	all := migrationStatements(t, name)
	from := strings.Index(all, "CREATE OR REPLACE FUNCTION delivery_claim_commands(")
	if from < 0 {
		t.Fatalf("%s defines no delivery_claim_commands", name)
	}
	to := strings.Index(all[from:], "\n$$;")
	if to < 0 {
		t.Fatalf("%s: the definition of delivery_claim_commands does not end", name)
	}
	return all[from : from+to+len("\n$$;")]
}

// A claim for a cell the registry does not hold records nothing: the claim time belongs to
// a registered cell's agent.
func TestDeliveryClaimOfAnUnregisteredCellRecordsNothing(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	if got := f.claim(t, "cell-unregistered"); len(got) != 0 {
		t.Fatalf("claimed %+v for an unregistered cell", got)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_cell_claims WHERE cell_id = 'cell-unregistered'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d claim times recorded for an unregistered cell", n)
	}
}

// The oldest due command decides how long the cell has waited, across tenants. A claimed
// command is not due until its claim expires, and a deferred one until its deferral ends,
// so neither counts as waiting; both still count as pending.
func TestDeliveryCellSignalsMeasureTheOldestDueCommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	envA := f.environment(t, doutTenant, "signals-a", "cell-0")
	envB := f.environment(t, doutOther, "signals-b", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, envA, uuid.NewString(), "a"))
	f.record(t, doutOther, deliveryRequest(doutOther, envB, uuid.NewString(), "b"))
	cmdA, cmdB := f.commands(t, doutTenant, envA)[0], f.commands(t, doutOther, envB)[0]
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_commands SET next_attempt_at = clock_timestamp() - interval '200 seconds' WHERE id = $1`, cmdA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_commands SET next_attempt_at = clock_timestamp() - interval '20 seconds' WHERE id = $1`, cmdB.ID); err != nil {
		t.Fatal(err)
	}

	s := f.signalOf(t, "cell-0")
	if s.Pending != 2 {
		t.Fatalf("pending = %d, want both tenants' commands", s.Pending)
	}
	if waited := s.ObservedAt.Sub(s.OldestDueAt); waited < 200*time.Second || waited > 260*time.Second {
		t.Fatalf("the oldest due command has waited %s, want about 200s (due %s, observed %s)", waited, s.OldestDueAt, s.ObservedAt)
	}

	claimed := f.claimBatch(t, "cell-0", 1)
	if len(claimed) != 1 || claimed[0].ID != cmdA.ID {
		t.Fatalf("claimed %+v, want the oldest command", claimed)
	}
	s = f.signalOf(t, "cell-0")
	if waited := s.ObservedAt.Sub(s.OldestDueAt); s.Pending != 2 || waited < 20*time.Second || waited > 80*time.Second {
		t.Fatalf("after the claim: pending %d, waited %s, want 2 and the other command's 20s", s.Pending, waited)
	}

	held := f.claimBatch(t, "cell-0", 1)
	if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), time.Hour, "not registered yet"); err != nil {
		t.Fatal(err)
	}
	s = f.signalOf(t, "cell-0")
	if s.Pending != 2 || !s.OldestDueAt.IsZero() {
		t.Fatalf("with one command claimed and one deferred: pending %d, oldest due %s, want 2 and none due", s.Pending, s.OldestDueAt)
	}

	f.expire(t, cmdA.ID)
	s = f.signalOf(t, "cell-0")
	if s.OldestDueAt.IsZero() || s.OldestDueAt.After(s.ObservedAt) {
		t.Fatalf("a command whose claim expired is not due: oldest due %s, observed %s", s.OldestDueAt, s.ObservedAt)
	}
}

// A command that left pending no longer waits, and a cell with no command shows zero.
func TestDeliveryFinishedCommandsDoNotWait(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "signals-done", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	held := f.claim(t, "cell-0")
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), "the snapshot does not match"); err != nil {
		t.Fatal(err)
	}
	if s := f.signalOf(t, "cell-0"); s.Pending != 0 || !s.OldestDueAt.IsZero() {
		t.Fatalf("after the command failed: pending %d, oldest due %s, want nothing", s.Pending, s.OldestDueAt)
	}
}

// Every registered cell is read with its status, so the collector can tell a retired cell
// from a served one; the statuses come from the cells table.
func TestDeliveryCellSignalsCarryEveryRegisteredCell(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	all, err := f.dispatch.CellSignals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var registered int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM cells`).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if len(all) != registered {
		t.Fatalf("read %d cells, the registry holds %d", len(all), registered)
	}
	for _, s := range all {
		if s.Status == "" || s.ObservedAt.IsZero() {
			t.Errorf("cell %s read without its status or observation time: %+v", s.CellID, s)
		}
	}
}

// The serving roles read the claim times and write none: only the claim function does.
func TestDeliveryServingRolesOnlyReadTheClaimTimes(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	f.claim(t, "cell-0")
	writes := []string{
		`INSERT INTO delivery_cell_claims (cell_id, last_claim_at) VALUES ('cell-1', now())`,
		`UPDATE delivery_cell_claims SET last_claim_at = now() + interval '1 hour'`,
		`DELETE FROM delivery_cell_claims`,
	}
	for _, q := range writes {
		if _, err := f.request.Exec(asTenant(doutTenant), q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("loop_runtime_api ran %q: %v, want permission denied", q, err)
		}
		if _, err := f.worker.Exec(context.Background(), q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("loop_runtime_worker ran %q: %v, want permission denied", q, err)
		}
	}
	// Every role that may hold privileges by default on new tables, by name.
	tx, _ := f.beginAdmin(t)
	for role, want := range map[string]string{
		"loop_runtime_api":    "SELECT",
		"loop_runtime_worker": "SELECT",
		"loop_console":        "",
	} {
		var held string
		if err := tx.QueryRow(context.Background(), `SELECT coalesce(string_agg(p, ',' ORDER BY p), '')
			FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']) p
			WHERE has_table_privilege($1, 'delivery_cell_claims', p)`, role).Scan(&held); err != nil {
			t.Fatalf("privileges of %s: %v", role, err)
		}
		if held != want {
			t.Errorf("%s holds %q on delivery_cell_claims, want %q", role, held, want)
		}
	}
	var n int
	if err := f.request.QueryRow(asTenant(doutTenant), `SELECT count(*) FROM delivery_cell_claims WHERE cell_id = 'cell-0'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("loop_runtime_api reads %d claim times of cell-0, %v; want 1", n, err)
	}
	if err := f.worker.QueryRow(context.Background(), `SELECT count(*) FROM delivery_cell_claims WHERE cell_id = 'cell-0'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("loop_runtime_worker reads %d claim times of cell-0, %v; want 1", n, err)
	}
}

// grantsOf is the grants line of a definition from deliveryFunctionDefinitions.
func grantsOf(def string) string {
	_, grants, _ := strings.Cut(def, "\ngrants: ")
	return grants
}

// deliveryFunctionDefinitions returns each delivery function's whole definition, with its
// grants, by signature. The owner is named "owner" and grantors are left out: the test runs
// the migrations again as another role than the chain's.
func deliveryFunctionDefinitions(t *testing.T, tx pgx.Tx) map[string]string {
	t.Helper()
	rows, err := tx.Query(context.Background(), `SELECT p.oid::regprocedure::text,
		pg_get_functiondef(p.oid) || E'\ngrants: ' || coalesce((
			SELECT string_agg(CASE WHEN x.grantee = p.proowner THEN 'owner' WHEN x.grantee = 0 THEN 'PUBLIC' ELSE x.grantee::regrole::text END
				|| ' ' || x.privilege_type || CASE WHEN x.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END, ',' ORDER BY 1)
			FROM aclexplode(p.proacl) x), 'default')
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public' AND p.prokind = 'f' AND p.proname LIKE 'delivery\_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var sig, def string
		if err := rows.Scan(&sig, &def); err != nil {
			t.Fatal(err)
		}
		out[sig] = def
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A command claimed again and again and never finished is never due for long, and still
// pending: its age counts from when it was recorded, claimed or not.
func TestDeliveryCellSignalsCarryTheOldestPendingCommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "signals-old", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "old"))
	cmd := f.commands(t, doutTenant, env)[0]
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_commands SET created_at = clock_timestamp() - interval '3 hours' WHERE id = $1`, cmd.ID); err != nil {
		t.Fatal(err)
	}
	claimed := f.claimBatch(t, "cell-0", 1)
	if len(claimed) != 1 || claimed[0].ID != cmd.ID {
		t.Fatalf("claimed %+v, want the old command", claimed)
	}
	s := f.signalOf(t, "cell-0")
	if age := s.ObservedAt.Sub(s.OldestPendingAt); age < 3*time.Hour || age > 3*time.Hour+time.Minute {
		t.Fatalf("the oldest pending command is %s old (recorded %s, observed %s), want about 3h", age, s.OldestPendingAt, s.ObservedAt)
	}
	if !s.OldestDueAt.IsZero() {
		t.Fatalf("a claimed command is due at %s", s.OldestDueAt)
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(claimed[0]), "gave up"); err != nil {
		t.Fatal(err)
	}
	if s = f.signalOf(t, "cell-0"); !s.OldestPendingAt.IsZero() {
		t.Fatalf("after the command failed, the oldest pending command was recorded %s, want none", s.OldestPendingAt)
	}
}
