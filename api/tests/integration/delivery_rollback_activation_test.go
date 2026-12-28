// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// A rollback through the outbox that the decision worker activates points the environment
// target at the release it brought back, in the decision's transaction, as a GitOps rollback
// does. A rollback is no deploy: it writes nothing to a build's event stream and queues no
// deploy effects; loop_runtime_rollbacks_total counts it (the rollback counter).
func TestADeliveredRollbackPointsTheEnvironmentTargetAtItsTarget(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "act-rb", "web")
	current, _ := f.releaseOfOperation(t, op)
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.ready(t, env, rev, s, 1, "web")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	effects := f.queuedEffects(t, env)

	back := releaseOf(env, "act-rb-back")
	f.ensureRelease(t, doutTenant, env.UID, back)
	if _, err := f.admin.Exec(context.Background(), `UPDATE releases SET status = 'SUPERSEDED' WHERE id = $1`, back); err != nil {
		t.Fatal(err)
	}
	in := operationRequest(env, ports.DeliveryOperationRollback, uuid.NewString(), "act-rb-back")
	in.Snapshot = snapshotOf("act-rb-back", "web")
	rb := f.beginOp(t, in)
	// OperatorRollback records the rollback with its operation in the transaction that asks for it.
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO rollbacks (id, tenant_id, project_id, environment,
		from_release_id, from_build_id, to_release_id, to_build_id, created_by, correlation_id, operation_id)
		SELECT 'rb-dout-' || $1, r.tenant_id, r.project_id, r.environment, $2, 'bld-from', r.id, r.build_id,
			'usr-rollback-asker', 'corr-rollback-asked', $1::uuid
		FROM releases r WHERE r.id = $3`, in.OperationID, current, back); err != nil {
		t.Fatalf("record the rollback: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.admin.Exec(context.Background(), `DELETE FROM rollbacks WHERE operation_id = $1::uuid`, in.OperationID)
	})
	f.acknowledged(t, env, "uid-2")
	f.observe(t, "cell-0", s, 2)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.statusIn(t, env, "uid-2", s, 2, true, component(env, rb.Revision, "web", "Ready"))
	wantPass(t, w, env, ports.DeliveryDecisionActivated)

	for id, want := range map[string]string{back: "ACTIVE", current: "SUPERSEDED"} {
		var got string
		if err := f.admin.QueryRow(context.Background(), `SELECT status FROM releases WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("release %s is %s, want %s", id, got, want)
		}
	}
	if desired, active, _ := f.target(t, env); desired != back || active != back {
		t.Fatalf("environment target = desired %q active %q, want both %s, the release the rollback brought back", desired, active, back)
	}
	var updatedBy, correlation string
	if err := f.admin.QueryRow(context.Background(), `SELECT t.updated_by, t.correlation_id FROM environment_targets t
		JOIN delivery_environments e ON e.tenant_id = t.tenant_id AND e.project_id = t.project_id AND e.environment = t.environment
		WHERE e.environment_uid = $1`, env.UID).Scan(&updatedBy, &correlation); err != nil {
		t.Fatal(err)
	}
	if updatedBy != "usr-rollback-asker" || correlation != "corr-rollback-asked" {
		t.Fatalf("environment target updated by %q with correlation %q, want the rollback's asker and correlation", updatedBy, correlation)
	}
	if got := f.queuedEffects(t, env); got != effects {
		t.Fatalf("queued effects = %d after the rollback, want %d: a rollback queues no deploy effects", got, effects)
	}
	_, backBuild := f.releaseOfOperation(t, in.OperationID)
	if types := eventTypes(f.buildEvents(t, backBuild)); slices.Contains(types, "deploy.live") || slices.Contains(types, "deploy.completed") {
		t.Fatalf("events of the target's build = %v, want no deploy events: a rollback is no deploy", types)
	}
}
