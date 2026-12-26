// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
)

// seedPinCell creates a cell with the given status and capacity (nil =
// unlimited) and removes it, and every tenant pinned to it, on cleanup.
func seedPinCell(t *testing.T, ctx context.Context, pool *pgxpool.Pool, cellID, status string, capacity *int) {
	t.Helper()
	cleanup := func() {
		_, _ = pool.Exec(ctx, `UPDATE tenants SET cell_id='cell-0' WHERE cell_id=$1`, cellID)
		_, _ = pool.Exec(ctx, `DELETE FROM cells WHERE cell_id=$1`, cellID)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := pool.Exec(ctx, `INSERT INTO cells(cell_id, display_name, status, capacity_tenants_max) VALUES ($1,$1,$2,$3)`,
		cellID, status, capacity); err != nil {
		t.Fatalf("seed cell: %v", err)
	}
}

func tenantCell(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID string) string {
	t.Helper()
	var c string
	if err := pool.QueryRow(ctx, `SELECT cell_id FROM tenants WHERE id=$1`, tenantID).Scan(&c); err != nil {
		t.Fatalf("read tenant cell: %v", err)
	}
	return c
}

func pinStore(pool *pgxpool.Pool) *PostgresCellStore {
	return &PostgresCellStore{DB: &db.PgxAdapter{Pool: pool}}
}

func TestPinTenantToCell_MovesTheTenantAndReturnsThePreviousCell(t *testing.T) {
	ctx, pool := meteringPool(t)
	seedGCTenant(t, ctx, pool, "tn-pin-move")
	seedPinCell(t, ctx, pool, "cell-pin-move", "active", nil)

	prev, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-move", "cell-pin-move")
	if err != nil {
		t.Fatalf("PinTenantToCell: %v", err)
	}
	if prev != "cell-0" || tenantCell(t, ctx, pool, "tn-pin-move") != "cell-pin-move" {
		t.Errorf("prev=%q now=%q, want cell-0 -> cell-pin-move", prev, tenantCell(t, ctx, pool, "tn-pin-move"))
	}
}

func TestPinTenantToCell_UnknownTenantIsTenantNotFound(t *testing.T) {
	ctx, pool := meteringPool(t)
	seedPinCell(t, ctx, pool, "cell-pin-nt", "active", nil)
	if _, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-absent", "cell-pin-nt"); !errors.Is(err, ErrCellPinnerTenantNotFound) {
		t.Fatalf("want ErrCellPinnerTenantNotFound, got %v", err)
	}
}

func TestPinTenantToCell_UnknownCellIsCellNotFound(t *testing.T) {
	ctx, pool := meteringPool(t)
	seedGCTenant(t, ctx, pool, "tn-pin-nc")
	if _, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-nc", "cell-pin-absent"); !errors.Is(err, ErrCellPinnerCellNotFound) {
		t.Fatalf("want ErrCellPinnerCellNotFound, got %v", err)
	}
}

func TestPinTenantToCell_InactiveCellIsNotPinnable(t *testing.T) {
	ctx, pool := meteringPool(t)
	seedGCTenant(t, ctx, pool, "tn-pin-drain")
	seedPinCell(t, ctx, pool, "cell-pin-drain", "draining", nil)
	if _, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-drain", "cell-pin-drain"); !errors.Is(err, ErrCellPinnerNotPinnable) {
		t.Fatalf("want ErrCellPinnerNotPinnable, got %v", err)
	}
	if got := tenantCell(t, ctx, pool, "tn-pin-drain"); got != "cell-0" {
		t.Errorf("a refused pin moved the tenant to %q", got)
	}
}

func TestPinTenantToCell_FullCellIsAtCapacity(t *testing.T) {
	ctx, pool := meteringPool(t)
	one := 1
	seedPinCell(t, ctx, pool, "cell-pin-full", "active", &one)
	seedGCTenant(t, ctx, pool, "tn-pin-occupant")
	seedGCTenant(t, ctx, pool, "tn-pin-mover")
	if _, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-occupant", "cell-pin-full"); err != nil {
		t.Fatalf("fill the cell: %v", err)
	}

	if _, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-mover", "cell-pin-full"); !errors.Is(err, ErrCellPinnerAtCapacity) {
		t.Fatalf("want ErrCellPinnerAtCapacity, got %v", err)
	}
}

func TestPinTenantToCell_RepinningToItsOwnFullCellIsAllowed(t *testing.T) {
	ctx, pool := meteringPool(t)
	one := 1
	seedPinCell(t, ctx, pool, "cell-pin-self", "active", &one)
	seedGCTenant(t, ctx, pool, "tn-pin-self")
	for i := 0; i < 2; i++ {
		if _, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-self", "cell-pin-self"); err != nil {
			t.Fatalf("pin #%d: %v", i+1, err)
		}
	}
}

// The capacity check and the move must be one atomic step, serialized with
// placement: otherwise two concurrent pins both read "room for one" and both
// move in. While another transaction holds the placement lock, a pin must not
// complete — it waits for the lock, and here gives up when its context expires.
func TestPinTenantToCell_WaitsForThePlacementLock(t *testing.T) {
	ctx, pool := meteringPool(t)
	seedGCTenant(t, ctx, pool, "tn-pin-lock")
	seedPinCell(t, ctx, pool, "cell-pin-lock", "active", nil)

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", dbtx.PlacementLockID); err != nil {
		t.Fatalf("hold placement lock: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, err := pinStore(pool).PinTenantToCell(waitCtx, "tn-pin-lock", "cell-pin-lock"); err == nil {
		t.Fatal("the pin completed while placement was locked by another transaction")
	}
	if got := tenantCell(t, ctx, pool, "tn-pin-lock"); got != "cell-0" {
		t.Fatalf("the tenant moved to %q without the placement lock", got)
	}

	if err := holder.Rollback(ctx); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	if _, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-lock", "cell-pin-lock"); err != nil {
		t.Fatalf("pin after the lock was released: %v", err)
	}
}

// A tenant with an environment is not moved to another cell: POST /projects creates the
// production environment on the tenant's cell, and a move would leave it there while the next
// deploy went to the new cell. Until the delivery protocol moves environments, the pin is
// refused, and the tenant stays where it is.
func TestPinTenantToCell_ATenantWithAProjectIsNotMoved(t *testing.T) {
	ctx, pool := meteringPool(t)
	seedGCTenant(t, ctx, pool, "tn-pin-project")
	seedPinCell(t, ctx, pool, "cell-pin-project", "active", nil)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM projects WHERE tenant_id=$1`, "tn-pin-project") })
	if _, err := pool.Exec(ctx, `INSERT INTO projects (id, tenant_id, name, created_by) VALUES ('p-pin-project', $1, 'web', 'u-' || $1)`,
		"tn-pin-project"); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	_, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-project", "cell-pin-project")

	if !errors.Is(err, ErrCellPinnerTenantHasEnvironments) {
		t.Fatalf("pin of a tenant with a project: %v, want ErrCellPinnerTenantHasEnvironments", err)
	}
	if got := tenantCell(t, ctx, pool, "tn-pin-project"); got != "cell-0" {
		t.Fatalf("the tenant moved to %q", got)
	}
	// Pinning it where it already is moves nothing, so it stays allowed.
	if _, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-project", "cell-0"); err != nil {
		t.Fatalf("pin to the tenant's own cell: %v", err)
	}
}

// backendOf returns the server process id of a transaction, which pg_blocking_pids names.
func backendOf(t *testing.T, ctx context.Context, tx pgx.Tx) int32 {
	t.Helper()
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("pg_backend_pid: %v", err)
	}
	return pid
}

// waitBlockedBehind returns once some backend waits on a lock the holder's transaction has, and
// fails the test if done delivers first: the statement that should have waited finished instead.
// Seeing the wait on the server, rather than a client deadline, keeps a statement the client gave
// up on from completing on the server after the holder ends.
func waitBlockedBehind(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holder int32, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("the statement finished (%v) without waiting for backend %d", err, holder)
		default:
		}
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`,
			holder).Scan(&blocked); err != nil {
			t.Fatalf("pg_blocking_pids behind %d: %v", holder, err)
		}
		if blocked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing waited behind backend %d within 30s", holder)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The check and the move hold the tenant's row, which creating a project also takes (its
// foreign key): a pin that starts while a project of the tenant is being created waits for it,
// then sees the project and refuses.
func TestPinTenantToCell_HoldsTheTenantRowAgainstANewProject(t *testing.T) {
	ctx, pool := meteringPool(t)
	seedGCTenant(t, ctx, pool, "tn-pin-race")
	seedPinCell(t, ctx, pool, "cell-pin-race", "active", nil)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM projects WHERE tenant_id=$1`, "tn-pin-race") })

	creator, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = creator.Rollback(ctx) }()
	if _, err := creator.Exec(ctx, `INSERT INTO projects (id, tenant_id, name, created_by) VALUES ('p-pin-race', $1, 'web', 'u-' || $1)`,
		"tn-pin-race"); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	pinned := make(chan error, 1)
	go func() {
		_, err := pinStore(pool).PinTenantToCell(ctx, "tn-pin-race", "cell-pin-race")
		pinned <- err
	}()
	waitBlockedBehind(t, ctx, pool, backendOf(t, ctx, creator), pinned)
	if err := creator.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := <-pinned; !errors.Is(err, ErrCellPinnerTenantHasEnvironments) {
		t.Fatalf("pin that waited for the project: %v, want ErrCellPinnerTenantHasEnvironments", err)
	}
	if got := tenantCell(t, ctx, pool, "tn-pin-race"); got != "cell-0" {
		t.Fatalf("the tenant moved to %q", got)
	}
}

// The other order of the same race: a pin that has read the tenant holds its row, so a project
// insert for the tenant waits until the pin commits. POST /projects reads the tenant's cell only
// after its insert, so the project lands on the cell the pin chose, never on the old one.
func TestPinTenantToCell_AProjectCreatedDuringThePinWaitsForIt(t *testing.T) {
	ctx, pool := meteringPool(t)
	seedGCTenant(t, ctx, pool, "tn-pin-first")
	seedPinCell(t, ctx, pool, "cell-pin-first", "active", nil)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM projects WHERE tenant_id=$1`, "tn-pin-first") })

	pin, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Rollback(ctx) }()
	if _, err := pinTenantToCellTx(ctx, pin, "tn-pin-first", "cell-pin-first"); err != nil {
		t.Fatalf("pin step: %v", err)
	}

	inserted := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, `INSERT INTO projects (id, tenant_id, name, created_by) VALUES ('p-pin-first', $1, 'web', 'u-' || $1)`,
			"tn-pin-first")
		inserted <- err
	}()
	waitBlockedBehind(t, ctx, pool, backendOf(t, ctx, pin), inserted)
	if err := pin.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := <-inserted; err != nil {
		t.Fatalf("project that waited for the pin: %v", err)
	}
	if got := tenantCell(t, ctx, pool, "tn-pin-first"); got != "cell-pin-first" {
		t.Fatalf("the project's tenant is on %q, want the pinned cell-pin-first", got)
	}
}
