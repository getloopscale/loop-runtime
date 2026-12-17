// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
)

// platform_events is the one outbox the console delivers webhooks from (getloopscale/loop-databases#18):
// the API's deploy events and the events platform services post to /internal/v1/events. The
// deploy outbox table it replaces is gone; what keeps the name is a view for the pods of the
// release before, which migration 000083 leaves for one release (expand and contract).
func TestTheDeployOutboxIsNowThePlatformOutbox(t *testing.T) {
	pool := testPool(t)
	var deploy, platform *string
	if err := pool.QueryRow(context.Background(), `
		SELECT (SELECT relkind::text FROM pg_class WHERE oid = to_regclass('public.deploy_events')),
		       (SELECT relkind::text FROM pg_class WHERE oid = to_regclass('public.platform_events'))`).Scan(&deploy, &platform); err != nil {
		t.Fatal(err)
	}
	if deploy != nil && *deploy != "v" {
		t.Errorf("deploy_events is a %q beside platform_events; only a view may keep the name", *deploy)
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

// The console of the release before drains deploy_events with this query and marks what it
// fanned out (loop-console internal/deploy_event_enqueuer before getloopscale/loop-console#865).
const previousConsoleDrainQuery = `
	SELECT id, transition_id, event_type, tenant_id, correlation_id, payload
	FROM deploy_events
	WHERE drained_at IS NULL
	ORDER BY id
	LIMIT $1
	FOR UPDATE SKIP LOCKED`

// During the rollout, and after a rollback of the console alone, a console pod of the release
// before still runs. It reads deploy_events, now a view of the deploy events in
// platform_events with the old columns. It may read it, but not lock or mark it: its drain
// fails and leaves every event undrained, and the new console delivers them. No event is lost
// or delivered under a key the new console does not know.
func TestThePreviousConsoleReadsTheDeployOutboxViewButCannotDrainIt(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "deploy-view-uid", "acct-deploy-view", "tn-deploy-view-a", "tn-deploy-view-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })
	ctx := context.Background()
	if _, err := lock.WithEnvironmentLock(ctx, workerPool(t), tn1, "view-project", "production",
		func(tx lock.Tx) (struct{}, error) {
			return struct{}{}, store.NewDeployEventStoreSqlc().AppendDeployEvent(ctx, &db.PgxTxAdapter{Tx: tx}, store.DeployEvent{
				TransitionID: "tr-deploy-view", EventType: "deploy.succeeded", TenantID: tn1,
				Payload: map[string]any{"event": "deploy.succeeded", "project": "view-project", "deploy_id": "d-view"},
			})
		}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewPlatformEventStore(&db.PgxAdapter{Pool: workerPool(t)}).Append(ctx, store.PlatformEvent{
		Source: "system:serviceaccount:loop-runtime-data-plane:loopdatabases", IdempotencyKey: "view-1",
		EventType: "database.read_only", TenantID: tn1, Payload: []byte(`{"event":"database.read_only"}`),
	}); err != nil {
		t.Fatal(err)
	}

	octx, super := auditPool(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL", "superuser")
	asConsole := func(f func(tx pgx.Tx) error) error {
		tx, err := super.Begin(octx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(octx) }()
		if _, err := tx.Exec(octx, "SET LOCAL ROLE loop_console"); err != nil {
			t.Fatalf("act as loop_console: %v", err)
		}
		return f(tx)
	}

	// It reads the deploy events with the old columns, and only those.
	if err := asConsole(func(tx pgx.Tx) error {
		rows, err := tx.Query(octx, `SELECT transition_id, event_type, project_id, deploy_id FROM deploy_events
			WHERE tenant_id = $1 AND drained_at IS NULL ORDER BY id`, tn1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var key, eventType, project, deploy string
			if err := rows.Scan(&key, &eventType, &project, &deploy); err != nil {
				return err
			}
			got = append(got, key+" "+eventType+" "+project+" "+deploy)
		}
		if strings.Join(got, "|") != "tr-deploy-view deploy.succeeded view-project d-view" {
			t.Errorf("the previous console reads %v; want the deploy event alone, with its old columns", got)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("the previous console's read of deploy_events: %v", err)
	}

	// Its drain is refused, and marks nothing.
	err := asConsole(func(tx pgx.Tx) error {
		rows, err := tx.Query(octx, previousConsoleDrainQuery, 100)
		if err != nil {
			return err
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = tx.Exec(octx, "UPDATE deploy_events SET drained_at = NOW() WHERE transition_id = 'tr-deploy-view'")
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("the previous console's drain = %v; want SQLSTATE 42501, the view is read only to it", err)
	}
	var undrained int
	if err := seed.QueryRowContext(ctx, "SELECT count(*) FROM platform_events WHERE tenant_id = $1 AND drained_at IS NULL", tn1).Scan(&undrained); err != nil {
		t.Fatal(err)
	}
	if undrained != 2 {
		t.Errorf("undrained events = %d after the previous console's drain; want 2", undrained)
	}
}

// An API pod of the release before still appends its deploy events to deploy_events while the
// rollout runs: the view takes the insert into platform_events, as a deploy event.
func TestThePreviousAPIStillAppendsDeployEventsThroughTheView(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "deploy-view-api-uid", "acct-deploy-view-api", "tn-deploy-view-api-a", "tn-deploy-view-api-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })
	ctx := context.Background()
	if _, err := workerPool(t).Exec(ctx, `
		INSERT INTO deploy_events (transition_id, event_type, tenant_id, project_id, deploy_id, correlation_id, payload)
		VALUES ('tr-previous-api', 'deploy.failed', $1, 'p', 'd-1', 'corr', '{"event":"deploy.failed"}')`, tn1); err != nil {
		t.Fatalf("the previous API's outbox insert: %v", err)
	}
	var source, key string
	if err := seed.QueryRowContext(ctx, "SELECT source, idempotency_key FROM platform_events WHERE tenant_id = $1", tn1).Scan(&source, &key); err != nil {
		t.Fatal(err)
	}
	if source != store.DeployEventSource || key != "tr-previous-api" {
		t.Errorf("recorded (%s, %s); want (%s, tr-previous-api)", source, key, store.DeployEventSource)
	}
}
