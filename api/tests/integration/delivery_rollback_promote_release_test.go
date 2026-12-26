// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The releases of a delivery promote and of a delivery rollback follow their operation
// (migration 000123), as a deploy's does since 000114. A promote's release, recorded READY in
// its target environment, moves the way a deploy's moves. A rollback names the SUPERSEDED
// release it brings back: its success makes that release ACTIVE and the one that was ACTIVE
// SUPERSEDED, and any other end moves no release. Its record in rollbacks closes with it.

// begunKind starts an operation of kind in env that names the release of content, with
// source as the source of a promote, and has the cell acknowledge its revision.
func (f decisionFixture) begunKind(t *testing.T, env ports.DeliveryEnvironment, kind ports.DeliveryOperationKind,
	content, source string) (string, int64) {
	t.Helper()
	op := uuid.NewString()
	in := operationRequest(env, kind, op, content)
	in.SourceEnvironmentUID = source
	in.Snapshot = snapshotOf(content, "web")
	rev := f.beginOp(t, in)
	f.acknowledged(t, env, "uid-"+content)
	return op, rev.Revision
}

// recordRollback records the rollback of operation op from release from to release to, IN_PROGRESS,
// as the rollback through the outbox records it with its operation.
func (f decisionFixture) recordRollback(t *testing.T, env ports.DeliveryEnvironment, op, from, to string) string {
	t.Helper()
	id := "rb-" + uuid.NewString()
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO rollbacks (id, tenant_id, project_id, environment,
		from_release_id, from_build_id, to_release_id, to_build_id, created_by, operation_id)
		VALUES ($1, $2, $3, $4, $5, 'bld-from', $6, 'bld-to', $7, $8)`,
		id, doutTenant, env.ProjectID, env.Environment, from, to, doutOwner, op); err != nil {
		t.Fatalf("record rollback %s: %v", id, err)
	}
	return id
}

// rollbackRecord is the status and failure reason of the rollback record id, and whether it
// finished.
func (f decisionFixture) rollbackRecord(t *testing.T, id string) (status, reason string, finished bool) {
	t.Helper()
	var at *time.Time
	if err := f.admin.QueryRow(context.Background(), `SELECT status, failure_reason, finished_at FROM rollbacks WHERE id = $1`,
		id).Scan(&status, &reason, &at); err != nil {
		t.Fatalf("rollback %s: %v", id, err)
	}
	return status, reason, at != nil
}

// A promote ends as a deploy ends, in its target environment: a success makes its release
// ACTIVE and the environment's ACTIVE one SUPERSEDED; a failure fails it; a cancellation
// cancels it.
func TestADeliveryPromoteMovesItsReleaseAsADeployDoes(t *testing.T) {
	for _, c := range []struct {
		transition, reason string
		want               []releaseStep
		previous           []releaseStep
	}{
		{"succeeded", "", []releaseStep{{"READY", "PENDING"}, {"PENDING", "ACTIVE"}}, []releaseStep{{"ACTIVE", "SUPERSEDED"}}},
		{"failed", "DELIVERY_FAILED", []releaseStep{{"READY", "PENDING"}, {"PENDING", "SYNC_FAILED"}}, nil},
		{"cancelled", "CANCELLED_BY_USER", []releaseStep{{"READY", "PENDING"}, {"PENDING", "CANCELLED"}}, nil},
	} {
		t.Run(c.transition, func(t *testing.T) {
			f := newDecisionFixture(t)
			source := f.environment(t, doutTenant, "drp-src-"+c.transition, "cell-0")
			env := f.environment(t, doutTenant, "drp-"+c.transition, "cell-0")
			previous := releaseOf(env, "before")
			f.seedRelease(t, env, previous, "ACTIVE")
			op, rev := f.begunKind(t, env, ports.DeliveryOperationPromote, "promoted", source.UID)
			released := releaseOf(env, "promoted")
			steps := f.releaseSteps(t, released, previous)
			f.finish(t, env, op, rev, c.transition, c.reason)
			wantSteps(t, released, steps(released), c.want...)
			wantSteps(t, previous, steps(previous), c.previous...)
		})
	}
}

// Every operation that names a release names one that exists, of its environment: a promote
// or a rollback asked for with none is refused when its transaction commits (LD037), and one
// that names a release of another environment too (LD036).
func TestADeliveryPromoteOrRollbackWithoutItsReleaseIsRefused(t *testing.T) {
	for _, kind := range []ports.DeliveryOperationKind{ports.DeliveryOperationPromote, ports.DeliveryOperationRollback} {
		for _, c := range []struct{ name, code string }{{"none", "LD037"}, {"of another environment", "LD036"}} {
			t.Run(string(kind)+", "+c.name, func(t *testing.T) {
				f := newDecisionFixture(t)
				source := f.environment(t, doutTenant, "drr-src", "cell-0")
				env := f.environment(t, doutTenant, "drr-"+string(kind), "cell-0")
				in := operationRequest(env, kind, uuid.NewString(), "missing")
				if kind == ports.DeliveryOperationPromote {
					in.SourceEnvironmentUID = source.UID
				}
				if c.code == "LD036" {
					f.seedRelease(t, source, in.ReleaseID, "SUPERSEDED")
				}
				tx, _ := f.begin(t, doutTenant)
				if _, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, in); err != nil {
					t.Fatalf("begin: %v", err)
				}
				if err := tx.Tx.Commit(asTenant(doutTenant)); pgCode(err) != c.code {
					t.Fatalf("commit = %v, want %s", err, c.code)
				}
				if got := f.inflightOperation(t, env); got != "" {
					t.Fatalf("in flight %q after the refused commit, want none", got)
				}
			})
		}
	}
}

// The release reaper leaves the READY release of a promote, which moves only with the end of
// its operation, as it leaves a deploy's.
func TestTheReleaseReaperLeavesTheReleaseOfADeliveryPromote(t *testing.T) {
	f := newDecisionFixture(t)
	source := f.environment(t, doutTenant, "drp-reaper-src", "cell-0")
	env := f.environment(t, doutTenant, "drp-reaper", "cell-0")
	f.begunKind(t, env, ports.DeliveryOperationPromote, "promoted", source.UID)
	released, plain := releaseOf(env, "promoted"), releaseOf(env, "plain")
	f.seedRelease(t, env, plain, "READY")
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `UPDATE releases SET created_at = now() - interval '100 years' WHERE id = ANY($1)`,
		[]string{released, plain}); err != nil {
		t.Fatal(err)
	}
	scanner := &store.PostgresStaleScanner{DB: &db.PgxAdapter{Pool: f.deliveryOutboxFixture.worker}}
	before := time.Now().AddDate(-50, 0, 0)
	rows, err := scanner.StaleReleaseRows(ctx, "", before, before)
	if err != nil {
		t.Fatalf("stale releases: %v", err)
	}
	var stale []string
	for _, r := range rows {
		stale = append(stale, r.ID)
	}
	if !slices.Equal(stale, []string{plain}) {
		t.Fatalf("stale releases = %v, want only %s", stale, plain)
	}
}

// A rollback that succeeds makes its target ACTIVE again and the release that was ACTIVE
// SUPERSEDED, in the transaction that ends the operation, and closes its record SUCCEEDED.
func TestADeliveryRollbackThatSucceedsReactivatesItsTarget(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "drb-succeeded", "cell-0")
	target, current := releaseOf(env, "v1"), releaseOf(env, "v2")
	f.seedRelease(t, env, target, "SUPERSEDED")
	f.seedRelease(t, env, current, "ACTIVE")
	steps := f.releaseSteps(t, target, current)
	op, rev := f.begunKind(t, env, ports.DeliveryOperationRollback, "v1", "")
	record := f.recordRollback(t, env, op, current, target)
	f.finish(t, env, op, rev, "succeeded", "")
	wantSteps(t, target, steps(target), releaseStep{"SUPERSEDED", "ACTIVE"})
	wantSteps(t, current, steps(current), releaseStep{"ACTIVE", "SUPERSEDED"})
	if status, reason, finished := f.rollbackRecord(t, record); status != "SUCCEEDED" || reason != "" || !finished {
		t.Fatalf("rollback record = %s %q finished %v, want SUCCEEDED, no reason, finished", status, reason, finished)
	}
	if got := f.activeRevision(t, env); got == nil || *got != rev {
		t.Fatalf("active revision = %v, want the rollback's %d", got, rev)
	}
}

// A rollback that fails or is cancelled moves no release: the release that was ACTIVE stays
// ACTIVE and the target stays SUPERSEDED, a target still. Its record closes FAILED with the
// reason.
func TestADeliveryRollbackThatDoesNotSucceedMovesNoRelease(t *testing.T) {
	for _, c := range []struct{ transition, reason string }{
		{"failed", "DELIVERY_FAILED"},
		{"cancelled", "CANCELLED_BY_USER"},
	} {
		t.Run(c.transition, func(t *testing.T) {
			f := newDecisionFixture(t)
			env := f.environment(t, doutTenant, "drb-"+c.transition, "cell-0")
			target, current := releaseOf(env, "v1"), releaseOf(env, "v2")
			f.seedRelease(t, env, target, "SUPERSEDED")
			f.seedRelease(t, env, current, "ACTIVE")
			steps := f.releaseSteps(t, target, current)
			op, rev := f.begunKind(t, env, ports.DeliveryOperationRollback, "v1", "")
			record := f.recordRollback(t, env, op, current, target)
			f.finish(t, env, op, rev, c.transition, c.reason)
			wantSteps(t, target, steps(target))
			wantSteps(t, current, steps(current))
			if status, reason, finished := f.rollbackRecord(t, record); status != "FAILED" || reason != c.reason || !finished {
				t.Fatalf("rollback record = %s %q finished %v, want FAILED %q, finished", status, reason, finished, c.reason)
			}
		})
	}
}

// A rollback that waited as pending and was superseded by a newer request never reached a
// cell: no release moves, and its record closes FAILED.
func TestADeliveryRollbackSupersededWhilePendingMovesNoRelease(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, _ := f.newDeployed(t, "drb-superseded", "web")
	target := releaseOf(env, "v0")
	f.seedRelease(t, env, target, "SUPERSEDED")
	steps := f.releaseSteps(t, target)
	pending := uuid.NewString()
	if got := f.requestOp(t, operationRequest(env, ports.DeliveryOperationRollback, pending, "v0")); got.Outcome != ports.DeliveryRequestPending {
		t.Fatalf("the rollback = %+v, want pending", got)
	}
	record := f.recordRollback(t, env, pending, releaseOf(env, "drb-superseded"), target)
	if got := f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v3")); got.Outcome != ports.DeliveryRequestPending {
		t.Fatalf("the deploy after it = %+v, want pending", got)
	}
	if got := f.operation(t, env, pending); got.State != "superseded" {
		t.Fatalf("the rollback ended as %+v, want superseded", got)
	}
	wantSteps(t, target, steps(target))
	if status, reason, finished := f.rollbackRecord(t, record); status != "FAILED" || reason == "" || !finished {
		t.Fatalf("rollback record = %s %q finished %v, want FAILED with a reason, finished", status, reason, finished)
	}
}

// A rollback whose target is no longer SUPERSEDED when it succeeds (a deleted project
// cancelled it) leaves the releases as they are, and its record closes FAILED naming why.
func TestADeliveryRollbackWhoseTargetLeftSupersededMovesNoRelease(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "drb-gone", "cell-0")
	target, current := releaseOf(env, "v1"), releaseOf(env, "v2")
	f.seedRelease(t, env, target, "SUPERSEDED")
	f.seedRelease(t, env, current, "ACTIVE")
	op, rev := f.begunKind(t, env, ports.DeliveryOperationRollback, "v1", "")
	record := f.recordRollback(t, env, op, current, target)
	f.setReleaseStatus(t, target, "CANCELLED")
	steps := f.releaseSteps(t, target, current)
	f.finish(t, env, op, rev, "succeeded", "")
	wantSteps(t, target, steps(target))
	wantSteps(t, current, steps(current))
	want := "the target release " + target + " is CANCELLED and was not made active"
	if status, reason, _ := f.rollbackRecord(t, record); status != "FAILED" || reason != want {
		t.Fatalf("rollback record = %s %q, want FAILED %q", status, reason, want)
	}
}

// A rollback's success supersedes the ACTIVE release of its own environment only.
func TestADeliveryRollbackSupersedesOnlyItsEnvironmentsRelease(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "drb-scope", "cell-0")
	target := releaseOf(env, "v1")
	f.seedRelease(t, env, target, "SUPERSEDED")
	sibling := ports.DeliveryEnvironment{ProjectID: env.ProjectID, Environment: "drb-scope-sibling"}
	siblingRelease := releaseOf(env, "sibling")
	f.seedRelease(t, sibling, siblingRelease, "ACTIVE")
	steps := f.releaseSteps(t, siblingRelease)
	op, rev := f.begunKind(t, env, ports.DeliveryOperationRollback, "v1", "")
	f.finish(t, env, op, rev, "succeeded", "")
	wantSteps(t, siblingRelease, steps(siblingRelease))
	if got := f.releaseStatus(t, target); got != "ACTIVE" {
		t.Fatalf("the target is %s, want ACTIVE", got)
	}
}
