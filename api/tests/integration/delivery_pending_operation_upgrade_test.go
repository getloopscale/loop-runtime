// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// A call to a delivery function that started before 000113 committed keeps the body it was
// compiled with (PL/pgSQL holds the compiled body of a call in progress), even when it
// first waits for the migration's locks and runs only after them. Here three sessions meet
// during the up: the migration holds the delivery tables; a session queues for the
// environments table behind it; an old call queues behind that session. Once the up
// commits, the queued session asks for an operation through the new
// delivery_request_operation (and, for the revision, cancels it and lets the environment go
// free) and commits; only then does the old body run.
//
// Whatever the old body does, the environment never ends up running nothing while an
// operation waits for it, nor running an operation whose row ended: either would leave it
// stuck for good. The old settlement and the old terminal transition are refused instead,
// and the worker's next call, through the new body, starts the operation that waits. The old
// revision under the ID of a request that ended without one is refused too.
func TestADeliveryCallInFlightAcrossThePendingOperationsUpLeavesNoOperationBehind(t *testing.T) {
	for _, old := range []string{"settle", "finish", "record"} {
		t.Run(old, func(t *testing.T) { oldBodyAcrossThePendingOperationsUp(t, old) })
	}
}

func oldBodyAcrossThePendingOperationsUp(t *testing.T, old string) {
	f := newDeliveryOutboxFixture(t)
	ctx := context.Background()
	owner := f.owner(t)
	// The store registers through 000113's columns, so the environment comes first.
	env := f.environment(t, doutTenant, "upgrade-"+old, "cell-0")
	pendingOperationsDown(t, owner)

	running, waiting := uuid.NewString(), uuid.NewString()
	// The operation in flight before the up: a bare revision for the settlement and the
	// revision, an operation of 000106 for the terminal transition.
	var runningRevision int64
	if old == "finish" {
		runningRevision = f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "run")).Revision
	} else {
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, running, "run"))
	}
	asked := operationRequest(env, ports.DeliveryOperationDeploy, waiting, "wait")

	migration, migrationPID := beginOwner(t, owner, pgx.TxOptions{})
	if _, err := migration.Exec(ctx, migrationStatements(t, "000113_delivery_pending_operations.up.sql")); err != nil {
		t.Fatalf("000113 up: %v", err)
	}

	queued, queuedPID := beginOwner(t, owner, pgx.TxOptions{})
	if _, err := queued.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
		t.Fatal(err)
	}
	locked := make(chan error, 1)
	go func() {
		_, err := queued.Exec(ctx, `LOCK TABLE delivery_environments IN ACCESS EXCLUSIVE MODE`)
		locked <- err
	}()
	waitBlockedBehind(t, f.admin, queuedPID, migrationPID, nil)

	// The old call, compiled now, before the up commits.
	var oldTx pgx.Tx
	switch old {
	case "settle":
		oldTx, _ = f.beginWorker(t)
	case "finish":
		oldTx = f.beginOwner(t)
	case "record":
		tx, _ := f.begin(t, doutTenant)
		oldTx = tx.Tx
	}
	var oldPID int32
	if err := oldTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&oldPID); err != nil {
		t.Fatal(err)
	}
	oldDone := make(chan struct{})
	var oldErr error
	go func() {
		defer close(oldDone)
		switch old {
		case "settle":
			_, oldErr = oldTx.Exec(ctx, `SELECT delivery_settle_operation($1, $2::uuid, $3::uuid)`, doutTenant, env.UID, running)
		case "finish":
			_, _, oldErr = finishIn(ctx, oldTx, finishing{env: env, operation: running, revision: runningRevision,
				transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery})
		case "record":
			_, oldErr = oldTx.Exec(ctx, `SELECT revision FROM delivery_record_revision($1, $2::uuid, $3::uuid, 'deploy', $4, $5)`,
				doutTenant, env.UID, waiting, asked.RequestDigest, asked.Snapshot)
		}
		if oldErr == nil {
			oldErr = oldTx.Commit(ctx)
		}
	}()
	waitBlockedBehind(t, f.admin, oldPID, migrationPID, oldDone)

	if err := migration.Commit(ctx); err != nil {
		t.Fatalf("commit 000113: %v", err)
	}
	if err := <-locked; err != nil {
		t.Fatalf("the queued session's lock: %v", err)
	}
	var outcome string
	if err := queued.QueryRow(ctx, `SELECT outcome FROM delivery_request_operation($1, $2::uuid, $3::uuid, 'deploy', $4, $5, $6, NULL, $7)`,
		doutTenant, env.UID, waiting, asked.RequestDigest, asked.Snapshot, asked.ReleaseID, asked.CorrelationID).Scan(&outcome); err != nil {
		t.Fatalf("request through the new body: %v", err)
	}
	if outcome != "pending" {
		t.Fatalf("the request behind the operation in flight = %s, want pending", outcome)
	}
	if old == "record" {
		// The request ends without a revision and the environment goes free, both through
		// the new bodies, before the old revision runs under the request's ID.
		if _, err := queued.Exec(ctx, `SELECT outcome FROM delivery_cancel($1, $2::uuid, $3::uuid)`, doutTenant, env.UID, waiting); err != nil {
			t.Fatalf("cancel the pending request: %v", err)
		}
		if _, err := queued.Exec(ctx, `SELECT delivery_settle_operation($1, $2::uuid, $3::uuid)`, doutTenant, env.UID, running); err != nil {
			t.Fatalf("settle through the new body: %v", err)
		}
	}
	if err := queued.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-oldDone

	f.noOperationLeftBehind(t, env)
	switch old {
	case "settle", "finish":
		requireLD(t, oldErr, "23514")
		// The worker calls again, now through the new body, and the operation that waited
		// starts.
		if old == "settle" {
			f.settle(t, doutTenant, env, running)
		} else {
			f.failInFlight(t, env, running)
		}
		if row := f.operation(t, env, waiting); row.State != "in_flight" || row.Revision == nil {
			t.Fatalf("the operation that waited after the worker's next call = %+v, want in flight with a revision", row)
		}
	case "record":
		requireLD(t, oldErr, "LD002")
		var revisions int
		if err := f.admin.QueryRow(ctx, `SELECT count(*) FROM delivery_revisions WHERE environment_uid = $1 AND operation_id = $2`,
			env.UID, waiting).Scan(&revisions); err != nil {
			t.Fatal(err)
		}
		if revisions != 0 {
			t.Fatalf("the cancelled request holds %d revisions, want none", revisions)
		}
	}
	f.noOperationLeftBehind(t, env)
}

// noOperationLeftBehind fails the test when the environment runs nothing while an operation
// waits for it, or runs an operation whose row is not in flight.
func (f deliveryOutboxFixture) noOperationLeftBehind(t *testing.T, env ports.DeliveryEnvironment) {
	t.Helper()
	var inflight, waiting, inflightState *string
	if err := f.admin.QueryRow(context.Background(), `SELECT e.inflight_operation_id::text,
		(SELECT o.operation_id::text FROM delivery_operations o WHERE o.environment_uid = e.environment_uid AND o.state = 'pending'),
		(SELECT o.state FROM delivery_operations o WHERE o.environment_uid = e.environment_uid AND o.operation_id = e.inflight_operation_id)
		FROM delivery_environments e WHERE e.environment_uid = $1`, env.UID).Scan(&inflight, &waiting, &inflightState); err != nil {
		t.Fatal(err)
	}
	if inflight == nil && waiting != nil {
		t.Fatalf("environment %s runs nothing while operation %s waits for it", env.UID, *waiting)
	}
	if inflight != nil && inflightState != nil && *inflightState != "in_flight" {
		t.Fatalf("environment %s runs operation %s, which ended as %s", env.UID, *inflight, *inflightState)
	}
}

// pendingOperationsDown takes 000113 back as the schema's owner and commits, so another
// session compiles the bodies before it; the test puts 000113 back if it has not when it
// ends.
func pendingOperationsDown(t *testing.T, owner interface {
	Begin(context.Context) (pgx.Tx, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}) {
	t.Helper()
	ctx := context.Background()
	apply := func(file string) error {
		tx, err := owner.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, migrationStatements(t, file)); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	// The migrations above 000113 go first and come back after it: one may replace a
	// function 000113 defines.
	above := migrationsDownAbove(t, 113)
	for _, down := range above {
		if err := apply(down); err != nil {
			t.Fatalf("%s: %v", down, err)
		}
	}
	if err := apply("000113_delivery_pending_operations.down.sql"); err != nil {
		t.Fatalf("000113 down: %v", err)
	}
	t.Cleanup(func() {
		var applied bool
		if err := owner.QueryRow(ctx, `SELECT to_regprocedure('delivery_request_operation(text, uuid, uuid, text, text, bytea, text, uuid, text)') IS NOT NULL`).Scan(&applied); err != nil {
			t.Errorf("is 000113 applied: %v", err)
			return
		}
		if !applied {
			if err := apply("000113_delivery_pending_operations.up.sql"); err != nil {
				t.Errorf("000113 up again: %v", err)
				return
			}
		}
		for i := len(above) - 1; i >= 0; i-- {
			up := strings.TrimSuffix(above[i], ".down.sql") + ".up.sql"
			if err := apply(up); err != nil {
				t.Errorf("%s again: %v", up, err)
				return
			}
		}
	})
}
