// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// Two build submissions of one account, as the gitops-pair journey sends them
// (#1424). Each submission runs in its own environment lock, whose transaction
// sets lock_timeout to 5s, and calls EnsureProject on that transaction. The
// first submission stays inside its transaction for longer than the timeout,
// the way a slow registry check kept it there on staging.
//
//	DATABASE_URL=postgres://loop_runtime:loop_runtime@host/db?sslmode=disable go test ./tests/integration/ -run AccountLock -v

// holdEnsureOpen runs EnsureProject for project inside the environment lock of
// tenant and keeps that transaction open until release is closed. It returns
// once EnsureProject has returned, and the channel that carries the result of
// the whole locked call.
func holdEnsureOpen(t *testing.T, pool *db.PgxAdapter, ensure func(context.Context, db.DBTX) error, tenant, project string, release <-chan struct{}) <-chan error {
	t.Helper()
	ensured := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		_, err := lock.WithEnvironmentLock(asTenant(tenant), pool.Pool, tenant, project, "production", func(tx lock.Tx) (struct{}, error) {
			err := ensure(asTenant(tenant), &db.PgxTxAdapter{Tx: tx})
			ensured <- err
			if err != nil {
				return struct{}{}, err
			}
			<-release
			return struct{}{}, nil
		})
		done <- err
	}()
	select {
	case err := <-ensured:
		if err != nil {
			t.Fatalf("the first submission's EnsureProject: %v", err)
		}
	case err := <-done:
		t.Fatalf("the first submission ended before EnsureProject returned: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first submission's EnsureProject did not return within 10s")
	}
	return done
}

// A redeploy of an existing project adds no row, so it has nothing to count
// against the plan and must not wait for another deploy of the account.
func TestAccountLock_RedeployOfExistingProjectDoesNotWaitForAnotherDeployOfTheAccount(t *testing.T) {
	store, std := projectCapStore(t)
	pool := tenantScopedRequestPool(t, 4)
	const owner, acct, tn1, tn2 = "acl-re-uid", "acct-acl-re", "tn-acl-re-a", "tn-acl-re-b"
	projectCapSeed(t, std, owner, acct, tn1, tn2, "pro")
	t.Cleanup(func() { projectCapCleanup(t, std, owner) })
	for _, p := range []string{"pair-a", "pair-b"} {
		if _, err := std.Exec(`INSERT INTO projects (id,tenant_id,name,created_by) VALUES ($1,$2,$3,$4)`, "proj-acl-"+p, tn1, p, owner); err != nil {
			t.Fatalf("seed project %s: %v", p, err)
		}
	}

	release := make(chan struct{})
	first := holdEnsureOpen(t, pool, func(ctx context.Context, tx db.DBTX) error {
		return store.EnsureProject(ctx, tx, tn1, "pair-a", owner)
	}, tn1, "pair-a", release)

	start := time.Now()
	_, err := lock.WithEnvironmentLock(asTenant(tn1), pool.Pool, tn1, "pair-b", "production", func(tx lock.Tx) (struct{}, error) {
		return struct{}{}, store.EnsureProject(asTenant(tn1), &db.PgxTxAdapter{Tx: tx}, tn1, "pair-b", owner)
	})
	waited := time.Since(start)
	close(release)
	if firstErr := <-first; firstErr != nil {
		t.Fatalf("the first submission: %v", firstErr)
	}

	if err != nil {
		t.Fatalf("a redeploy of pair-b failed while a deploy of pair-a of the same account was in flight (waited %s): %v", waited, err)
	}
	if waited > 2*time.Second {
		t.Fatalf("a redeploy of pair-b waited %s for a deploy of pair-a of the same account; it must not wait at all", waited)
	}
}

// Two deploys that each add a new project do serialize on the account, so the
// cap holds. When the wait passes lock_timeout, the second one gets
// LOCK_TIMEOUT (503 with Retry-After, send again), never a raw database error that the API
// answers as 500.
func TestAccountLock_NewProjectThatCannotGetTheAccountLockIsALockTimeout(t *testing.T) {
	store, std := projectCapStore(t)
	pool := tenantScopedRequestPool(t, 4)
	const owner, acct, tn1, tn2 = "acl-new-uid", "acct-acl-new", "tn-acl-new-a", "tn-acl-new-b"
	projectCapSeed(t, std, owner, acct, tn1, tn2, "pro")
	t.Cleanup(func() { projectCapCleanup(t, std, owner) })

	release := make(chan struct{})
	first := holdEnsureOpen(t, pool, func(ctx context.Context, tx db.DBTX) error {
		return store.EnsureProject(ctx, tx, tn1, "new-a", owner)
	}, tn1, "new-a", release)

	_, err := lock.WithEnvironmentLock(asTenant(tn2), pool.Pool, tn2, "new-b", "production", func(tx lock.Tx) (struct{}, error) {
		return struct{}{}, store.EnsureProject(asTenant(tn2), &db.PgxTxAdapter{Tx: tx}, tn2, "new-b", owner)
	})
	close(release)
	if firstErr := <-first; firstErr != nil {
		t.Fatalf("the first submission: %v", firstErr)
	}

	var typed *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &typed) || typed.Code != "LOCK_TIMEOUT" {
		t.Fatalf("a new project that cannot get the account lock must be LOCK_TIMEOUT; got %v", err)
	}
	var n int
	if err := std.QueryRow(`SELECT count(*) FROM projects WHERE tenant_id = $1 AND name = 'new-b'`, tn2).Scan(&n); err != nil {
		t.Fatalf("count new-b: %v", err)
	}
	if n != 0 {
		t.Fatalf("the timed-out deploy must not insert its project; found %d rows", n)
	}
}

// Two first deploys of the same new project, on an account with one project
// left in its plan. The second one waits for the account lock while the first
// adds the project; once it gets the lock the project exists, so it is a
// redeploy and must succeed, not count itself against the cap.
func TestAccountLock_SecondFirstDeployOfTheSameProjectIsARedeploy(t *testing.T) {
	store, std := projectCapStore(t)
	pool := tenantScopedRequestPool(t, 4)
	const owner, acct, tn1, tn2 = "acl-same-uid", "acct-acl-same", "tn-acl-same-a", "tn-acl-same-b"
	projectCapSeed(t, std, owner, acct, tn1, tn2, "starter") // cap = 1, account empty
	t.Cleanup(func() { projectCapCleanup(t, std, owner) })

	release := make(chan struct{})
	first := holdEnsureOpen(t, pool, func(ctx context.Context, tx db.DBTX) error {
		return store.EnsureProject(ctx, tx, tn1, "same", owner)
	}, tn1, "same", release)

	second := make(chan error, 1)
	go func() {
		_, err := lock.WithEnvironmentLock(asTenant(tn1), pool.Pool, tn1, "same", "staging", func(tx lock.Tx) (struct{}, error) {
			return struct{}{}, store.EnsureProject(asTenant(tn1), &db.PgxTxAdapter{Tx: tx}, tn1, "same", owner)
		})
		second <- err
	}()

	// Release the first deploy only once the second waits for the account lock.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var waiting int
		if err := std.QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second deploy never waited for the account lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("the first deploy: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("the second first deploy of the same project must be a redeploy once the first commits; got %v", err)
	}
}
