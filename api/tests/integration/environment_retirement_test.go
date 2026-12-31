// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

// recordedMarkers keeps the deletion markers the retirement writes on Tenant entries.
type recordedMarkers struct{ marked []projects.DeletionMarker }

func (m *recordedMarkers) MarkEnvironmentDeletion(_ context.Context, _, _, _ string, marker projects.DeletionMarker) (bool, error) {
	m.marked = append(m.marked, marker)
	return true, nil
}

// The project deletion worker's retirement of an environment, against the outbox and the
// workflow runs as production wires them: on the worker pool. Registered, with a run open,
// the environment's deletion is recorded and closes it to new runs, cancels the run and marks
// nothing while the run has not stopped. Once the cell reports the stop, the marker carries
// the deletion's key and its cell, and the deletion waits for that cell. The cell's
// confirmation of the retirement completes it: the environment is deleted, environment.deleted
// is written once, and the attempt after it is done.
func TestEnvironmentRetirementFromRegisteredToConfirmed(t *testing.T) {
	f := newWorkflowRunFixture(t)
	ctx := asTenant(wfrTenant)
	const name = "retire-e2e"
	env, rev := f.environment(t, wfrTenant, name)
	open := f.start(t, startRequest(wfrTenant, env, rev, name, "agent"))
	f.running(t, open.RunID)

	workerPool := &db.PgxAdapter{Pool: f.worker}
	outbox := &store.PostgresDeliveryOutbox{DB: workerPool}
	markers := &recordedMarkers{}
	retirement := &projects.EnvironmentRetirement{
		Outbox: outbox, Reader: workerPool, Runs: &store.PostgresWorkflowRuns{DB: workerPool}, Markers: markers,
	}
	deletion := projects.ProjectDeleteInput{
		TenantID: wfrTenant, ProjectName: "proj-" + name, Environment: name,
		DeletionID: "6a0f5e2c-6b52-4d0e-8f43-1c2b3a4d5e6f",
	}
	retire := func() error { return retirement.Retire(ctx, deletion, "proj-"+name, name) }
	// The deletion of the whole project finds the environment in the outbox while it is live,
	// whether a deploy reached it or not (#2030).
	if got, err := retirement.Environments(ctx, wfrTenant, "proj-"+name); err != nil || !reflect.DeepEqual(got, []string{name}) {
		t.Fatalf("live delivery environments of the project = %v, %v; want [%s]", got, err, name)
	}

	if err := retire(); !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("first attempt = %v, want it waiting on the open run", err)
	}
	if got := f.get(t, open.RunID); got.State != ports.WorkflowRunCancelling {
		t.Fatalf("the open run is %s after the first attempt, want Cancelling", got.State)
	}
	if len(markers.marked) != 0 {
		t.Fatalf("marked %v while the run is cancelling", markers.marked)
	}
	if _, err := f.runs.Start(ctx, startRequest(wfrTenant, env, rev, name+"-late", "agent")); !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
		t.Fatalf("a run started after the deletion was recorded: %v, want ErrDeliveryEnvironmentDeleting", err)
	}
	if err := retire(); !errors.Is(err, projects.ErrDeletionWaiting) || len(markers.marked) != 0 {
		t.Fatalf("attempt before the stop = %v with markers %v, want it waiting and nothing marked", err, markers.marked)
	}

	f.stopped(t, open.RunID)
	if err := retire(); !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("attempt after the stop = %v, want it waiting on the cell", err)
	}
	cells, err := outbox.DeletionCells(ctx, wfrTenant, env.UID)
	if err != nil || len(cells) != 1 || cells[0].CellID != wfrCell {
		t.Fatalf("deletion cells = %+v, %v; want %s alone", cells, err, wfrCell)
	}
	want := projects.DeletionMarker{Epoch: cells[0].PlacementEpoch, Revision: cells[0].Revision, Cells: []string{wfrCell}}
	if len(markers.marked) != 1 || !reflect.DeepEqual(markers.marked[0], want) {
		t.Fatalf("markers %+v, want one at the deletion's key %+v", markers.marked, want)
	}

	confirmRetirement(t, outbox, env, want)
	if err := retire(); err != nil {
		t.Fatalf("attempt after the cell confirmed: %v", err)
	}
	var deleted bool
	var events int
	if err := f.admin.QueryRow(context.Background(), `SELECT deleted_at IS NOT NULL FROM delivery_environments
		WHERE environment_uid = $1`, env.UID).Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM platform_events
		WHERE event_type = 'environment.deleted' AND idempotency_key LIKE $1`, "delivery/"+env.UID+"/%").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if !deleted || events != 1 {
		t.Fatalf("after the confirmation the environment is deleted %v with %d environment.deleted, want true and 1", deleted, events)
	}
	if len(markers.marked) != 1 {
		t.Fatalf("markers %+v after the deletion completed, want the one", markers.marked)
	}
	if got, err := retirement.Environments(ctx, wfrTenant, "proj-"+name); err != nil || len(got) != 0 {
		t.Fatalf("live delivery environments of the project after the deletion = %v, %v; want none", got, err)
	}
}

// confirmRetirement claims the cell's retire command of the deletion and confirms it, as the
// cell's agent does once the environment is gone from the cell.
func confirmRetirement(t *testing.T, outbox *store.PostgresDeliveryOutbox, env ports.DeliveryEnvironment, key projects.DeletionMarker) {
	t.Helper()
	claimed, err := outbox.Claim(context.Background(), wfrCell, doutLease, 50)
	if err != nil {
		t.Fatalf("claim in %s: %v", wfrCell, err)
	}
	for _, c := range claimed {
		if c.EnvironmentUID != env.UID || c.Kind != ports.DeliveryCommandRetire {
			continue
		}
		if c.Revision != key.Revision || c.PlacementEpoch != key.Epoch {
			t.Fatalf("retire command at %d/%d, want the deletion's key %d/%d", c.PlacementEpoch, c.Revision, key.Epoch, key.Revision)
		}
		if err := outbox.ConfirmRetirement(context.Background(), claimOf(c)); err != nil {
			t.Fatalf("confirm the retirement in %s: %v", wfrCell, err)
		}
		return
	}
	t.Fatalf("no retire command of %s to claim in %s among %d", env.UID, wfrCell, len(claimed))
}
