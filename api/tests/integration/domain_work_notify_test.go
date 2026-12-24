// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainsadapter"
)

// The domain provisioner runs on the leader, and the DELETE or verification that marks a
// domain may be served by another replica. Migration 000101 makes every commit that moves
// a domain into verified or removing notify domainsadapter.DomainWorkChannel, so the
// provisioner scans at once instead of up to 30 seconds later (#1352).

// seedDomainsForWork inserts one domain per status, for a tenant of its own, and deletes
// them when the test ends. It returns the domain names in the order of statuses.
func seedDomainsForWork(t *testing.T, super *pgxpool.Pool, statuses ...string) []string {
	t.Helper()
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tenantID := "tn-work-" + suffix
	seedTenantForBuild(t, super, tenantID)
	var names []string
	for i, status := range statuses {
		name := fmt.Sprintf("d%d-%s.work.example", i, suffix)
		if _, err := super.Exec(ctx, `INSERT INTO custom_domains
			(id, tenant_id, project_name, app_name, environment, domain, status, verification_token)
			VALUES ($1, $2, 'my-app', 'api', 'production', $3, $4, 'token')`,
			fmt.Sprintf("dom-%d-%s", i, suffix), tenantID, name, status); err != nil {
			t.Fatalf("seed domain %s: %v", name, err)
		}
		names = append(names, name)
	}
	t.Cleanup(func() {
		if _, err := super.Exec(context.Background(), `DELETE FROM custom_domains WHERE tenant_id = $1`, tenantID); err != nil {
			t.Errorf("delete the seeded domains: %v", err)
		}
	})
	return names
}

// nextWorkFor waits for the next notification about one of mine, skipping any other
// domain's, which a test running beside this one may send.
func nextWorkFor(t *testing.T, conn *pgx.Conn, mine map[string]bool) string {
	t.Helper()
	for {
		waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		n, err := conn.WaitForNotification(waitCtx)
		cancel()
		if err != nil {
			t.Fatalf("no notification on %s: %v", domainsadapter.DomainWorkChannel, err)
		}
		if mine[n.Payload] {
			return n.Payload
		}
	}
}

// Moving a domain into removing or verified notifies; a move to another status does not,
// nor does the provisioner's claim, which writes removing over removing on every scan and
// would otherwise wake it forever. Notifications arrive in commit order, so the next one
// after a write that must not notify is the next one that must.
func TestDomainWork_TheStatusesTheProvisionerActsOnNotifyAndNothingElse(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	ctx := context.Background()
	names := seedDomainsForWork(t, super, "active", "active", "pending_verification")
	removed, degraded, verified := names[0], names[1], names[2]
	mine := map[string]bool{removed: true, degraded: true, verified: true}

	listener, err := worker.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := listener.Hijack()
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "LISTEN "+domainsadapter.DomainWorkChannel); err != nil {
		t.Fatal(err)
	}
	domains := &store.PostgresDomainStore{DB: &db.PgxAdapter{Pool: worker}}

	// As the DELETE handler does.
	if err := domains.TransitionStatus(ctx, removed, "active", "removing"); err != nil {
		t.Fatal(err)
	}
	if got := nextWorkFor(t, conn, mine); got != removed {
		t.Fatalf("after marking %s removing, the next notification was for %s", removed, got)
	}

	// Neither of these may notify.
	if _, err := domains.FindRemoving(ctx); err != nil {
		t.Fatal(err)
	}
	if err := domains.TransitionStatus(ctx, degraded, "active", "degraded"); err != nil {
		t.Fatal(err)
	}
	// As the verification handler does.
	if err := domains.TransitionStatus(ctx, verified, "pending_verification", "verified"); err != nil {
		t.Fatal(err)
	}
	if got := nextWorkFor(t, conn, mine); got != verified {
		t.Fatalf("the next notification was for %s, want %s: the claim of a removing row or a move to degraded notified", got, verified)
	}

	// A row created already verified, as no handler does today, still has work for the
	// provisioner.
	inserted := "inserted-" + verified
	mine[inserted] = true
	if _, err := super.Exec(ctx, `INSERT INTO custom_domains
		(id, tenant_id, project_name, app_name, environment, domain, status, verification_token)
		SELECT 'dom-' || $1, tenant_id, project_name, app_name, environment, $1, 'verified', 'token'
		FROM custom_domains WHERE domain = $2`, inserted, verified); err != nil {
		t.Fatal(err)
	}
	if got := nextWorkFor(t, conn, mine); got != inserted {
		t.Fatalf("after inserting %s as verified, the next notification was for %s", inserted, got)
	}
}

// The listener the background loops run wakes the provisioner on such a commit, made over
// another connection, as the API replica that served the DELETE would.
func TestDomainWork_TheListenerWakesOnAMarkFromAnotherConnection(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	names := seedDomainsForWork(t, super, "active")

	woken := make(chan struct{}, 16)
	l := domainsadapter.NewWorkListener(worker, func() { woken <- struct{}{} }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	select {
	case <-woken: // the scan every start of listening asks for
	case <-time.After(10 * time.Second):
		t.Fatal("the listener did not start listening")
	}
	if _, err := super.Exec(context.Background(),
		`UPDATE custom_domains SET status = 'removing' WHERE domain = $1`, names[0]); err != nil {
		t.Fatal(err)
	}
	select {
	case <-woken:
	case <-time.After(10 * time.Second):
		t.Fatalf("marking %s removing did not wake the provisioner", names[0])
	}
}
