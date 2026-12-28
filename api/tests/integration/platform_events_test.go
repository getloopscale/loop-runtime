// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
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

// Every platform event carries its own id in its payload, as event_id, the row's id in
// decimal as a JSON string. The console delivers the payload as the webhook body and forwards
// event_id as X-LoopScale-Event-Id, so a receiver counts one event once across the retries of
// a delivery and across its deliveries to several webhooks. Each writer gets it: a service's
// event and a deploy event, and a caller that names an event_id of its own gets the row's.
// Two events never share one, and a read again finds the same.
func TestAPlatformEventCarriesItsOwnIDInItsPayload(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "platform-event-id-uid", "acct-platform-event-id", "tn-platform-event-id-a", "tn-platform-event-id-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })
	ctx := context.Background()
	worker := workerPool(t)
	events := store.NewPlatformEventStore(&db.PgxAdapter{Pool: worker})
	const source = "system:serviceaccount:loop-runtime-data-plane:loopdatabases"
	for _, ev := range []store.PlatformEvent{
		{Source: source, IdempotencyKey: "event-id-1", EventType: "database.read_only", TenantID: tn1,
			Payload: []byte(`{"event":"database.read_only","database":"db-1"}`)},
		{Source: source, IdempotencyKey: "event-id-2", EventType: "database.read_only", TenantID: tn1,
			Payload: []byte(`{"event":"database.read_only","database":"db-2","event_id":"forged"}`)},
	} {
		if created, err := events.Append(ctx, ev); err != nil || !created {
			t.Fatalf("append %s = %v, %v; want created", ev.IdempotencyKey, created, err)
		}
	}
	tx, err := worker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.NewDeployEventStoreSqlc().AppendDeployEvent(ctx, &db.PgxTxAdapter{Tx: tx}, store.DeployEvent{
		TransitionID: "event-id-deploy", EventType: "deploy.succeeded", TenantID: tn1,
		Payload: map[string]any{"event": "deploy.succeeded", "project": "proj-event-id"},
	}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("append the deploy event: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	first := platformEventIDs(t, tn1)
	if len(first) != 3 {
		t.Fatalf("events of %s = %v; want the three appended", tn1, first)
	}
	seen := map[string]string{}
	for key, ids := range first {
		if ids.payloadID != strconv.FormatInt(ids.rowID, 10) {
			t.Errorf("%s: payload event_id = %q; want its row id %d as a string", key, ids.payloadID, ids.rowID)
		}
		if other, ok := seen[ids.payloadID]; ok {
			t.Errorf("%s and %s share event_id %q", key, other, ids.payloadID)
		}
		seen[ids.payloadID] = key
	}
	if again := platformEventIDs(t, tn1); len(again) != len(first) {
		t.Fatalf("a second read found %v; want %v", again, first)
	} else {
		for key, ids := range first {
			if again[key] != ids {
				t.Errorf("%s: read again as %+v; want %+v", key, again[key], ids)
			}
		}
	}
}

// event_id cannot be taken away from an event, nor changed: a write of the payload that drops
// it or names another gets the row's id back.
func TestAPlatformEventKeepsItsIDThroughAPayloadUpdate(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "platform-event-id-kept-uid", "acct-platform-event-id-kept", "tn-platform-event-id-kept-a", "tn-platform-event-id-kept-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })
	ctx := context.Background()
	if _, err := store.NewPlatformEventStore(&db.PgxAdapter{Pool: workerPool(t)}).Append(ctx, store.PlatformEvent{
		Source: "system:serviceaccount:loop-runtime-data-plane:loopdatabases", IdempotencyKey: "event-id-kept",
		EventType: "database.blocked", TenantID: tn1, Payload: []byte(`{"event":"database.blocked"}`),
	}); err != nil {
		t.Fatal(err)
	}
	octx, super := auditPool(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL", "superuser")
	for name, update := range map[string]string{
		"dropped": `UPDATE platform_events SET payload = payload - 'event_id' WHERE tenant_id = $1`,
		"changed": `UPDATE platform_events SET payload = payload || '{"event_id":"0"}' WHERE tenant_id = $1`,
	} {
		if _, err := super.Exec(octx, update, tn1); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for key, ids := range platformEventIDs(t, tn1) {
			if ids.payloadID != strconv.FormatInt(ids.rowID, 10) {
				t.Errorf("%s: %s payload event_id = %q; want its row id %d", name, key, ids.payloadID, ids.rowID)
			}
		}
	}
}

type platformEventID struct {
	rowID     int64
	payloadID string
}

// platformEventIDs reads, for each event of the tenant by its idempotency key, the row's id and
// the event_id of its payload, as the console reads them: through loop_console, which crosses
// tenants on this table.
func platformEventIDs(t *testing.T, tenant string) map[string]platformEventID {
	t.Helper()
	octx, super := auditPool(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL", "superuser")
	tx, err := super.Begin(octx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(octx) }()
	if _, err := tx.Exec(octx, "SET LOCAL ROLE loop_console"); err != nil {
		t.Fatalf("act as loop_console: %v", err)
	}
	rows, err := tx.Query(octx, `SELECT id, idempotency_key, payload FROM platform_events WHERE tenant_id = $1`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]platformEventID{}
	for rows.Next() {
		var (
			id      int64
			key     string
			payload []byte
		)
		if err := rows.Scan(&id, &key, &payload); err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			t.Fatalf("%s: payload %s: %v", key, payload, err)
		}
		var named string
		if raw, ok := fields["event_id"]; !ok {
			t.Errorf("%s: payload %s has no event_id", key, payload)
		} else if err := json.Unmarshal(raw, &named); err != nil {
			t.Errorf("%s: event_id %s is not a string", key, raw)
		}
		out[key] = platformEventID{rowID: id, payloadID: named}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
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
