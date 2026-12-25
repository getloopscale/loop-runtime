// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The release of a delivery deploy follows its operation (#1649): the end of the operation
// moves the release in the same transaction, along the release lifecycle of pkg/statemachine.
// The fixture records the READY release each deploy names, as a deploy through the outbox
// does, and these tests end the operation each way an operation ends.

// releaseStep is one change of a release's status, in the order the database made them.
type releaseStep struct{ from, to string }

func (s releaseStep) String() string { return s.from + "->" + s.to }

// seedRelease records a release of the environment under id, in status, with the project
// and build it refers to; the outbox fixture's cleanup removes them.
func (f decisionFixture) seedRelease(t *testing.T, env ports.DeliveryEnvironment, id, status string) {
	t.Helper()
	ctx := context.Background()
	projectRef := "prj-dout-" + env.ProjectID
	build := "bld-dout-" + uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO projects (id, tenant_id, name, created_by) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			[]any{projectRef, doutTenant, env.ProjectID, doutOwner}},
		{`INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by, project_ref)
			VALUES ($1, $2, $3, $4, 'RELEASING', $5, $6, $7)`,
			[]any{build, doutTenant, env.ProjectID, env.Environment, "corr-" + build, doutOwner, projectRef}},
		{`INSERT INTO releases (id, build_id, tenant_id, project_id, environment, status, correlation_id, created_by, project_ref)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			[]any{id, build, doutTenant, env.ProjectID, env.Environment, status, "corr-" + build, doutOwner, projectRef}},
	} {
		if _, err := f.admin.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed release %s: %s: %v", id, q.sql, err)
		}
	}
}

// releaseSteps records every change of status of the releases ids; the returned function
// reads the steps of one release.
func (f decisionFixture) releaseSteps(t *testing.T, ids ...string) func(id string) []releaseStep {
	t.Helper()
	ctx := context.Background()
	name := "drs_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = "'" + id + "'"
	}
	for _, q := range []string{
		`CREATE TABLE ` + name + ` (n BIGSERIAL, id TEXT, from_status TEXT, to_status TEXT)`,
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
			SET search_path = pg_catalog, public AS $$
			BEGIN INSERT INTO %s (id, from_status, to_status) VALUES (NEW.id, OLD.status, NEW.status); RETURN NEW; END $$`, name, name),
		fmt.Sprintf(`CREATE TRIGGER %s AFTER UPDATE OF status ON releases FOR EACH ROW
			WHEN (NEW.id IN (%s) AND OLD.status IS DISTINCT FROM NEW.status) EXECUTE FUNCTION %s()`,
			name, strings.Join(quoted, ", "), name),
	} {
		if _, err := f.admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`DROP TRIGGER IF EXISTS ` + name + ` ON releases`,
			`DROP FUNCTION IF EXISTS ` + name + `()`, `DROP TABLE IF EXISTS ` + name} {
			if _, err := f.admin.Exec(context.Background(), q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		}
	})
	return func(id string) []releaseStep {
		t.Helper()
		rows, err := f.admin.Query(context.Background(), `SELECT from_status, to_status FROM `+name+` WHERE id = $1 ORDER BY n`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var steps []releaseStep
		for rows.Next() {
			var s releaseStep
			if err := rows.Scan(&s.from, &s.to); err != nil {
				t.Fatal(err)
			}
			steps = append(steps, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return steps
	}
}

func (f decisionFixture) releaseStatus(t *testing.T, id string) string {
	t.Helper()
	var status string
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM releases WHERE id = $1`, id).Scan(&status); err != nil {
		t.Fatalf("status of release %s: %v", id, err)
	}
	return status
}

func wantSteps(t *testing.T, id string, got []releaseStep, want ...releaseStep) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("release %s went %v, want %v", id, got, want)
	}
}

func (f decisionFixture) setReleaseStatus(t *testing.T, id, status string) {
	t.Helper()
	if _, err := f.admin.Exec(context.Background(), `UPDATE releases SET status = $2 WHERE id = $1`, id, status); err != nil {
		t.Fatalf("release %s to %s: %v", id, status, err)
	}
}

// A deploy the worker activates makes its release ACTIVE, by way of PENDING, and the
// release that was ACTIVE in the environment SUPERSEDED, in the transaction that ends the
// operation.
func TestADeliveryDeployThatSucceedsActivatesItsRelease(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.certified(t, w, "drs-succeeded")
	released, previous := releaseOf(env, "drs-succeeded"), releaseOf(env, "before")
	f.seedRelease(t, env, previous, "ACTIVE")
	steps := f.releaseSteps(t, released, previous)
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.succeededOnce(t, env, op, rev)
	wantSteps(t, released, steps(released), releaseStep{"READY", "PENDING"}, releaseStep{"PENDING", "ACTIVE"})
	wantSteps(t, previous, steps(previous), releaseStep{"ACTIVE", "SUPERSEDED"})
}

// A deploy that waited as pending and was superseded by a newer request never reached a
// cell: its release is CANCELLED, by way of PENDING, when the newer request ends it.
func TestADeliveryDeploySupersededWhilePendingCancelsItsRelease(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, _ := f.newDeployed(t, "drs-superseded", "web")
	pending := uuid.NewString()
	if got := f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, pending, "v2")); got.Outcome != ports.DeliveryRequestPending {
		t.Fatalf("the second deploy = %+v, want pending", got)
	}
	released := releaseOf(env, "v2")
	steps := f.releaseSteps(t, released)
	if got := f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v3")); got.Outcome != ports.DeliveryRequestPending {
		t.Fatalf("the third deploy = %+v, want pending", got)
	}
	if got := f.operation(t, env, pending); got.State != "superseded" {
		t.Fatalf("the second deploy ended as %+v, want superseded", got)
	}
	wantSteps(t, released, steps(released), releaseStep{"READY", "PENDING"}, releaseStep{"PENDING", "CANCELLED"})
}

// A deploy the tenant cancels cancels its release.
func TestADeliveryDeployThatIsCancelledCancelsItsRelease(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, _ := f.newDeployed(t, "drs-cancelled", "web")
	released := releaseOf(env, "drs-cancelled")
	steps := f.releaseSteps(t, released)
	if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op); err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
		t.Fatalf("cancel = %+v, %v; want cancelled", d, err)
	}
	wantSteps(t, released, steps(released), releaseStep{"READY", "PENDING"}, releaseStep{"PENDING", "CANCELLED"})
}

// A deploy that fails fails its release: SYNC_FAILED, by way of PENDING.
func TestADeliveryDeployThatFailsFailsItsRelease(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "drs-failed", "web")
	released := releaseOf(env, "drs-failed")
	steps := f.releaseSteps(t, released)
	f.finish(t, env, op, rev, "failed", "DELIVERY_FAILED")
	wantSteps(t, released, steps(released), releaseStep{"READY", "PENDING"}, releaseStep{"PENDING", "SYNC_FAILED"})
}

// A release already past PENDING keeps its state: a project deleted cancels its releases,
// and the lifecycle has no way back from CANCELLED. The environment's ACTIVE release stays.
func TestADeliveryDeployLeavesAReleasePastPendingAsItIs(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.certified(t, w, "drs-past")
	released, previous := releaseOf(env, "drs-past"), releaseOf(env, "before")
	f.seedRelease(t, env, previous, "ACTIVE")
	f.setReleaseStatus(t, released, "CANCELLED")
	steps := f.releaseSteps(t, released, previous)
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.succeededOnce(t, env, op, rev)
	wantSteps(t, released, steps(released))
	wantSteps(t, previous, steps(previous))
}

// A deploy names a release that exists: one asked for with none is refused when its
// transaction commits, and one whose release went since cannot end.
func TestADeliveryDeployWithNoReleaseRowIsRefused(t *testing.T) {
	t.Run("asked for", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.environment(t, doutTenant, "drs-none-asked", "cell-0")
		in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "drs-none-asked")
		tx, _ := f.begin(t, doutTenant)
		if _, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, in); err != nil {
			t.Fatalf("begin: %v", err)
		}
		if err := tx.Tx.Commit(asTenant(doutTenant)); pgCode(err) != "LD037" {
			t.Fatalf("commit = %v, want LD037", err)
		}
		if got := f.inflightOperation(t, env); got != "" {
			t.Fatalf("in flight %q after the refused commit, want none", got)
		}
	})
	t.Run("ended", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "drs-none-ended", "web")
		if _, err := f.admin.Exec(context.Background(), `DELETE FROM releases WHERE id = $1`, releaseOf(env, "drs-none-ended")); err != nil {
			t.Fatal(err)
		}
		if err := f.tryFinish(t, env, op, rev, "failed", "DELIVERY_FAILED"); pgCode(err) != "LD037" {
			t.Fatalf("finish = %v, want LD037", err)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
}

// A deploy names a release of its own environment: one of another is refused when the
// deploy's transaction commits, and when the operation ends.
func TestADeliveryDeployThatNamesAnotherEnvironmentsReleaseIsRefused(t *testing.T) {
	t.Run("asked for", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.environment(t, doutTenant, "drs-other-asked", "cell-0")
		other := f.environment(t, doutTenant, "drs-other-asked-env", "cell-0")
		in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "drs-other-asked")
		f.seedRelease(t, other, in.ReleaseID, "READY")
		tx, _ := f.begin(t, doutTenant)
		if _, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, in); err != nil {
			t.Fatalf("begin: %v", err)
		}
		if err := tx.Tx.Commit(asTenant(doutTenant)); pgCode(err) != "LD036" {
			t.Fatalf("commit = %v, want LD036", err)
		}
	})
	t.Run("ended", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "drs-other-ended", "web")
		released := releaseOf(env, "drs-other-ended")
		if _, err := f.admin.Exec(context.Background(), `UPDATE releases SET environment = 'elsewhere' WHERE id = $1`, released); err != nil {
			t.Fatal(err)
		}
		if err := f.tryFinish(t, env, op, rev, "failed", "DELIVERY_FAILED"); pgCode(err) != "LD036" {
			t.Fatalf("finish = %v, want LD036", err)
		}
		if got := f.releaseStatus(t, released); got != "READY" {
			t.Fatalf("the release is %s, want READY", got)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
}

func (f decisionFixture) tryFinish(t *testing.T, env ports.DeliveryEnvironment, op string, rev int64, transition, reasonCode string) error {
	t.Helper()
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// delivery_environments is scoped by app.tenant_id for every role but the worker's.
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT * FROM delivery_finish_operation($1, $2, $3, $4, $5, $6, '')`,
		doutTenant, env.UID, op, rev, transition, reasonCode); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (f decisionFixture) finish(t *testing.T, env ports.DeliveryEnvironment, op string, rev int64, transition, reasonCode string) {
	t.Helper()
	if err := f.tryFinish(t, env, op, rev, transition, reasonCode); err != nil {
		t.Fatalf("finish %s as %s: %v", op, transition, err)
	}
}

// A deploy asks for its operation before it records its release, in one transaction (the
// worker's role runs an outbox function only as its transaction's first write): the release
// is checked when the transaction commits, not when the operation is written.
func TestADeliveryDeployMayRecordItsReleaseAfterItsOperation(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "drs-after", "cell-0")
	f.ensureRelease(t, doutTenant, env.UID, releaseOf(env, "drs-after-build"))
	var build string
	if err := f.admin.QueryRow(context.Background(), `SELECT build_id FROM releases WHERE id = $1`,
		releaseOf(env, "drs-after-build")).Scan(&build); err != nil {
		t.Fatal(err)
	}
	in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "drs-after")
	tx, _ := f.begin(t, doutTenant)
	if _, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, in); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Tx.Exec(asTenant(doutTenant), `INSERT INTO releases (id, build_id, tenant_id, project_id, environment, status, correlation_id, created_by)
		VALUES ($1, $2, $3, $4, $5, 'READY', $6, $7)`, in.ReleaseID, build, doutTenant, env.ProjectID, env.Environment, "corr-"+build, doutOwner); err != nil {
		t.Fatalf("record the release after the operation: %v", err)
	}
	if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got := f.inflightOperation(t, env); got != in.OperationID {
		t.Fatalf("in flight %q, want %s", got, in.OperationID)
	}
}
