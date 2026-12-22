// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// platform_events is the one outbox the console delivers webhooks from (getloopscale/loop-databases#18):
// the API's deploy events and the events platform services post to /internal/v1/events. The
// deploy outbox table it replaces is gone, and so is the view migration 000083 kept for the pods
// of the release before (dropped by 000090, the contract half).
func TestTheDeployOutboxIsNowThePlatformOutbox(t *testing.T) {
	pool := testPool(t)
	var deploy, platform *string
	if err := pool.QueryRow(context.Background(), `
		SELECT (SELECT relkind::text FROM pg_class WHERE oid = to_regclass('public.deploy_events')),
		       (SELECT relkind::text FROM pg_class WHERE oid = to_regclass('public.platform_events'))`).Scan(&deploy, &platform); err != nil {
		t.Fatal(err)
	}
	if deploy != nil {
		t.Errorf("deploy_events is still a %q beside platform_events", *deploy)
	}
	if platform == nil || *platform != "r" {
		t.Fatalf("platform_events = %v, want a table", platform)
	}
}

// A service's event is recorded once per source and idempotency key: the same key again is a
// duplicate, the same key from another source is another event, and a tenant that does not
// exist is named as such. The route runs this on the worker pool, across tenants.
func TestPlatformEventStoreRecordsAnEventOncePerSourceAndKey(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "platform-events-uid", "acct-platform-events", "tn-platform-events-a", "tn-platform-events-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) }) // platform_events cascades with the tenant
	ctx := context.Background()
	events := store.NewPlatformEventStore(&db.PgxAdapter{Pool: workerPool(t)})
	ev := store.PlatformEvent{
		Source:         "system:serviceaccount:loop-runtime-data-plane:loopdatabases",
		IdempotencyKey: "db-abc:read_only:1",
		EventType:      "database.read_only",
		TenantID:       tn1,
		Payload:        []byte(`{"event":"database.read_only","database":"db-abc"}`),
	}

	created, err := events.Append(ctx, ev)
	if err != nil || !created {
		t.Fatalf("first append = %v, %v; want created", created, err)
	}
	created, err = events.Append(ctx, ev)
	if err != nil || created {
		t.Fatalf("same source and key again = %v, %v; want a duplicate, not an error", created, err)
	}
	other := ev
	other.Source = "system:serviceaccount:loop-runtime-system:another"
	if created, err = events.Append(ctx, other); err != nil || !created {
		t.Fatalf("same key from another source = %v, %v; want another event", created, err)
	}
	missing := ev
	missing.TenantID = "tn-platform-events-missing"
	missing.IdempotencyKey = "db-gone:read_only:1" // a recorded key would be a duplicate before the tenant is checked
	if _, err = events.Append(ctx, missing); !errors.Is(err, store.ErrUnknownTenant) {
		t.Fatalf("append for a tenant that does not exist = %v; want store.ErrUnknownTenant", err)
	}
	if got := platformEventsOf(t, tn1); got != 2 {
		t.Fatalf("events recorded for %s = %d; want 2", tn1, got)
	}
}

// The console drains the outbox with this query as loop_console (loop-console
// internal/deploy_event_enqueuer): the columns it reads, the lock it takes and the mark it
// leaves. A change of either side that breaks it fails here.
const consoleDrainQuery = `
	SELECT id, source, idempotency_key, event_type, tenant_id, correlation_id, payload
	FROM platform_events
	WHERE drained_at IS NULL
	ORDER BY id
	LIMIT $1
	FOR UPDATE SKIP LOCKED`

func TestTheConsoleDrainsThePlatformOutbox(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "platform-drain-uid", "acct-platform-drain", "tn-platform-drain-a", "tn-platform-drain-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })
	ctx := context.Background()
	if _, err := store.NewPlatformEventStore(&db.PgxAdapter{Pool: workerPool(t)}).Append(ctx, store.PlatformEvent{
		Source: "system:serviceaccount:loop-runtime-data-plane:loopdatabases", IdempotencyKey: "drain-1",
		EventType: "database.size_warning", TenantID: tn1, CorrelationID: "corr-drain",
		Payload: []byte(`{"event":"database.size_warning"}`),
	}); err != nil {
		t.Fatal(err)
	}

	octx, super := auditPool(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL", "superuser")
	tx, err := super.Begin(octx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(octx) }()
	if _, err := tx.Exec(octx, "SET LOCAL ROLE loop_console"); err != nil {
		t.Fatalf("act as loop_console: %v", err)
	}
	rows, err := tx.Query(octx, consoleDrainQuery, 1000)
	if err != nil {
		t.Fatalf("the console's drain query: %v", err)
	}
	var found bool
	for rows.Next() {
		var (
			id                             int64
			source, key, eventType, tenant string
			correlation                    *string
			payload                        []byte
		)
		if err := rows.Scan(&id, &source, &key, &eventType, &tenant, &correlation, &payload); err != nil {
			t.Fatal(err)
		}
		if tenant == tn1 && key == "drain-1" {
			found = true
			if eventType != "database.size_warning" || correlation == nil || *correlation != "corr-drain" ||
				source != "system:serviceaccount:loop-runtime-data-plane:loopdatabases" {
				t.Errorf("drained (%s, %s, %v); want the event as appended", source, eventType, correlation)
			}
			defer func(id int64) {
				if _, err := tx.Exec(octx, "UPDATE platform_events SET drained_at = NOW() WHERE id = $1", id); err != nil {
					t.Errorf("the console marks the event drained: %v", err)
				}
			}(id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("the console's drain did not see the event")
	}
}

// platformEventsOf reads the outbox through the request role scoped to the tenant.
func platformEventsOf(t *testing.T, tenant string) int {
	t.Helper()
	ctx := context.Background()
	tx, err := poolFor(t, dbURL()).Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
		t.Fatalf("scope to %s: %v", tenant, err)
	}
	var n int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM platform_events WHERE tenant_id = $1", tenant).Scan(&n); err != nil {
		t.Fatalf("count platform events: %v", err)
	}
	return n
}
