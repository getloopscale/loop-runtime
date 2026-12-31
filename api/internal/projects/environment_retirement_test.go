// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects_test

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

// deliveryPlane is the outbox, the workflow runs and the Tenant entry of environments its
// cells' operators deliver, with the order of every change it saw. A run settles when it is
// terminal, released and reported stopped; the test moves those facts as the cell would.
type deliveryPlane struct {
	log      *stepLog
	envs     map[string]string // environment name -> UID
	requests []ports.DeliveryDeletionRequest
	runs     map[string]*planeRun
	cells    []ports.DeliveryDeletionCell
	marked   map[string]projects.DeletionMarker
	// stopOnCancel ends a cancelled run at once, as a cell that already reported it stopped.
	stopOnCancel bool
}

type planeRun struct {
	env                         string
	state                       string
	terminal, released, stopped bool
}

func newDeliveryPlane(log *stepLog) *deliveryPlane {
	return &deliveryPlane{
		log:    log,
		envs:   map[string]string{"production": "6f7a1a52-0000-4000-8000-000000000001"},
		runs:   map[string]*planeRun{},
		cells:  []ports.DeliveryDeletionCell{{CellID: "cell-1", PlacementEpoch: 3, Revision: 9}},
		marked: map[string]projects.DeletionMarker{},
	}
}

func (p *deliveryPlane) LiveEnvironment(_ context.Context, _ db.DBTX, _, _, environment string) (ports.DeliveryEnvironment, bool, error) {
	uid, ok := p.envs[environment]
	return ports.DeliveryEnvironment{UID: uid}, ok, nil
}

// LiveEnvironmentsOfProject lists every environment the plane holds as the project's, in
// name order, as the outbox lists the live environments of a project.
func (p *deliveryPlane) LiveEnvironmentsOfProject(_ context.Context, _ db.DBTX, _, _ string) ([]ports.DeliveryEnvironment, error) {
	names := make([]string, 0, len(p.envs))
	for name := range p.envs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ports.DeliveryEnvironment, 0, len(names))
	for _, name := range names {
		out = append(out, ports.DeliveryEnvironment{UID: p.envs[name], Environment: name})
	}
	return out, nil
}

func (p *deliveryPlane) RecordDeletion(_ context.Context, in ports.DeliveryDeletionRequest) (ports.DeliveryDeletion, error) {
	p.log.calls = append(p.log.calls, "record:"+in.EnvironmentUID)
	p.requests = append(p.requests, in)
	completed := true
	for _, c := range p.cells {
		completed = completed && c.Confirmed
	}
	return ports.DeliveryDeletion{EnvironmentUID: in.EnvironmentUID, OperationID: in.OperationID,
		PlacementEpoch: 3, Revision: 9, Completed: completed}, nil
}

func (p *deliveryPlane) DeletionCells(context.Context, string, string) ([]ports.DeliveryDeletionCell, error) {
	return p.cells, nil
}

func (p *deliveryPlane) UnsettledInEnvironment(_ context.Context, _, environmentUID string) ([]ports.UnsettledRun, error) {
	var out []ports.UnsettledRun
	for id, r := range p.runs {
		if p.envs[r.env] == environmentUID && !(r.terminal && r.released && r.stopped) {
			out = append(out, ports.UnsettledRun{RunID: id, State: r.state, Terminal: r.terminal})
		}
	}
	return out, nil
}

func (p *deliveryPlane) Cancel(_ context.Context, _, runID string) (ports.WorkflowRun, error) {
	r := p.runs[runID]
	if r.terminal {
		return ports.WorkflowRun{}, errors.New("a terminal run was cancelled")
	}
	p.log.calls = append(p.log.calls, "cancel:"+runID)
	r.state = "Cancelling"
	if p.stopOnCancel {
		r.state, r.terminal, r.released, r.stopped = "Cancelled", true, true, true
	}
	return ports.WorkflowRun{}, nil
}

func (p *deliveryPlane) MarkEnvironmentDeletion(_ context.Context, _, _, environment string, marker projects.DeletionMarker) (bool, error) {
	p.log.calls = append(p.log.calls, "mark:"+environment)
	p.marked[environment] = marker
	return true, nil
}

func (p *deliveryPlane) retirement() *projects.EnvironmentRetirement {
	return &projects.EnvironmentRetirement{Outbox: p, Runs: p, Markers: p}
}

func retiringDeleter(log *stepLog, plane *deliveryPlane) *projects.ProjectDeleter {
	targets := newFakeDeleteEnvTargetStore()
	targets.targets = []store.EnvironmentTarget{{TenantID: "tn-1", ProjectID: "web", Environment: "production"}}
	return projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore: newFakeDeleteBuildStore(), EnvTargetStore: targets, ProjectStore: &fakeDeleteProjectStore{},
		Locker: &fakeDeleteLocker{}, GitOps: loggedGitOps{log}, Environments: loggedEnvironments{log},
		Retirement: plane.retirement(),
	})
}

var productionDelete = projects.ProjectDeleteInput{
	TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web", Environment: "production",
	DeletionID: "2b1d7c4e-0000-4000-8000-0000000000aa",
}

// The deletion of a whole project retires every environment the cells' operators deliver for
// it, also one no deploy ever reached: the preview environment a project is created with has
// no environment target, and a deletion that read its environments from the targets alone
// retired production and left the preview registered, so its namespace was never retired and
// the Tenant waited for it forever (#2030).
func TestProjectDeletionRetiresEveryDeliveredEnvironmentOfTheProject(t *testing.T) {
	log := &stepLog{}
	plane := newDeliveryPlane(log)
	plane.envs["preview"] = "6f7a1a52-0000-4000-8000-000000000002"
	whole := productionDelete
	whole.Environment = ""

	_, err := retiringDeleter(log, plane).Delete(context.Background(), whole)

	if !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("delete = %v, want it waiting on the cells", err)
	}
	var recorded []string
	for _, r := range plane.requests {
		recorded = append(recorded, r.EnvironmentUID)
	}
	want := []string{plane.envs["preview"], plane.envs["production"]}
	if !reflect.DeepEqual(recorded, want) {
		t.Fatalf("deletions recorded for %v, want one for preview and one for production %v", recorded, want)
	}
	if _, ok := plane.marked["preview"]; !ok {
		t.Fatalf("no deletion marker on the preview entry; marked %v", plane.marked)
	}
}

// A run still open when the deletion is recorded is cancelled, and nothing reaches the cells
// while it has not settled: no marker, so no tombstone and no retirement under the run, and
// the environment stays on the tenant.
func TestEnvironmentDeletionCancelsRunsAndMarksNothingUntilTheySettle(t *testing.T) {
	log := &stepLog{}
	plane := newDeliveryPlane(log)
	plane.runs["run-1"] = &planeRun{env: "production", state: "Running"}

	_, err := retiringDeleter(log, plane).Delete(context.Background(), productionDelete)

	if !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("delete = %v, want it waiting on the run", err)
	}
	want := "record:" + plane.envs["production"] + ",cancel:run-1"
	if got := strings.Join(log.calls, ","); got != want {
		t.Fatalf("steps %s, want %s", got, want)
	}
}

// Each fact of a settled run is waited for: a run cancelling, a terminal run that still holds
// its reservation, and a released run its cell has not reported stopped all hold the marker.
func TestEnvironmentDeletionWaitsForEachFactOfASettledRun(t *testing.T) {
	cases := map[string]planeRun{
		"cancelling":            {env: "production", state: "Cancelling"},
		"reservation held":      {env: "production", state: "Cancelled", terminal: true, stopped: true},
		"stop not yet reported": {env: "production", state: "Succeeded", terminal: true, released: true},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			log := &stepLog{}
			plane := newDeliveryPlane(log)
			plane.runs["run-1"] = &run

			err := plane.retirement().Retire(context.Background(), productionDelete, "web", "production")

			if !errors.Is(err, projects.ErrDeletionWaiting) {
				t.Fatalf("retire = %v, want it waiting on the run", err)
			}
			if len(plane.marked) != 0 {
				t.Fatalf("marked %v while a run has not settled", plane.marked)
			}
		})
	}
}

// Once the runs settled, the marker carries the deletion's key and every cell of it. The
// environment stays on the tenant until each cell confirmed its retirement, and leaves it on
// the attempt after the last confirmation.
func TestEnvironmentLeavesTheTenantOnlyAfterEveryCellConfirmed(t *testing.T) {
	log := &stepLog{}
	plane := newDeliveryPlane(log)
	plane.stopOnCancel = true
	plane.runs["run-1"] = &planeRun{env: "production", state: "Running"}
	plane.cells = append(plane.cells, ports.DeliveryDeletionCell{CellID: "cell-2", PlacementEpoch: 3, Revision: 9, Confirmed: true})
	deleter := retiringDeleter(log, plane)

	_, err := deleter.Delete(context.Background(), productionDelete)
	if !errors.Is(err, projects.ErrDeletionWaiting) || !strings.Contains(err.Error(), "cell-1") {
		t.Fatalf("first attempt = %v, want it waiting on cell-1", err)
	}
	if got := plane.marked["production"]; !reflect.DeepEqual(got, projects.DeletionMarker{Epoch: 3, Revision: 9, Cells: []string{"cell-1", "cell-2"}}) {
		t.Fatalf("marker %+v, want epoch 3, revision 9 and both cells", got)
	}
	if strings.Contains(strings.Join(log.calls, ","), "tenant:") {
		t.Fatalf("steps %v: the environment left the tenant before cell-1 confirmed", log.calls)
	}

	plane.cells[0].Confirmed = true
	if _, err := deleter.Delete(context.Background(), productionDelete); err != nil {
		t.Fatalf("attempt after every confirmation: %v", err)
	}
	calls := strings.Join(log.calls, ",")
	if !strings.HasSuffix(calls, "tenant:production,gitops:production") {
		t.Fatalf("steps %s, want the environment off the tenant at the end", calls)
	}
}

// The deletion is recorded under one operation per environment, the same on every attempt, so
// a retry replays it and two environments of one project deletion never share it.
func TestEnvironmentDeletionOperationIsStablePerEnvironment(t *testing.T) {
	log := &stepLog{}
	plane := newDeliveryPlane(log)
	plane.envs["preview"] = "6f7a1a52-0000-4000-8000-000000000002"
	retirement := plane.retirement()
	whole := productionDelete
	whole.Environment = ""

	for _, env := range []string{"production", "preview", "production"} {
		if err := retirement.Retire(context.Background(), whole, "web", env); !errors.Is(err, projects.ErrDeletionWaiting) {
			t.Fatalf("retire %s = %v, want it waiting on the cell", env, err)
		}
	}

	first, preview, again := plane.requests[0], plane.requests[1], plane.requests[2]
	if first.OperationID != again.OperationID || first.RequestDigest != again.RequestDigest {
		t.Errorf("attempts recorded %s and %s, want the same operation", first.OperationID, again.OperationID)
	}
	if first.OperationID == preview.OperationID {
		t.Errorf("both environments recorded under %s", first.OperationID)
	}
}

// An environment of a GitOps cell is not registered for delivery: nothing is recorded or
// marked, and the deletion goes on as before.
func TestEnvironmentDeletionOfAGitOpsCellRecordsNothing(t *testing.T) {
	log := &stepLog{}
	plane := newDeliveryPlane(log)
	delete(plane.envs, "production")

	if _, err := retiringDeleter(log, plane).Delete(context.Background(), productionDelete); err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(log.calls, ","); got != "tenant:production,gitops:production" {
		t.Fatalf("steps %s, want only the tenant and the GitOps path", got)
	}
}

// A deletion that waits on runs or cells is tried again soon and is not counted as a failing
// attempt: its wait stays short however long the cells take.
func TestDeletionWorkerWaitsWithoutBackingOff(t *testing.T) {
	waiting := deleterFunc(func(context.Context, projects.ProjectDeleteInput) (*projects.ProjectDeleteOutput, error) {
		return nil, projects.ErrDeletionWaiting
	})
	start := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	queue := &memoryDeletions{now: start, ops: map[string]*ports.ProjectDeletion{
		"op-1": {ID: "op-1", TenantID: "tn-1", ProjectName: "web", State: ports.ProjectDeletionDeleting, NextAttemptAt: start},
	}}
	worker := newWorker(queue, waiting)

	for i := 0; i < 8; i++ {
		queue.now = queue.ops["op-1"].NextAttemptAt
		before := queue.now
		if err := worker.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if wait := queue.ops["op-1"].NextAttemptAt.Sub(before); wait > 30*time.Second {
			t.Fatalf("wait after %d attempts is %v, want a few seconds", i+1, wait)
		}
	}
	if op := queue.ops["op-1"]; op.State != ports.ProjectDeletionDeleting || !strings.Contains(op.LastError, "waits") {
		t.Fatalf("operation %+v: want still deleting, saying what it waits on", op)
	}
}

// Once every cell confirmed, the deletion is complete and an attempt taken again after the
// environment left the tenant finds nothing more to do: it writes no marker on an entry that
// is gone.
func TestEnvironmentDeletionCompletedMarksNothingAgain(t *testing.T) {
	log := &stepLog{}
	plane := newDeliveryPlane(log)
	plane.cells[0].Confirmed = true

	if err := plane.retirement().Retire(context.Background(), productionDelete, "web", "production"); err != nil {
		t.Fatal(err)
	}

	if len(plane.marked) != 0 {
		t.Fatalf("marked %v after the deletion completed", plane.marked)
	}
}

// Every environment of a project deletion is carried as far as it goes on each attempt: one
// waiting on its cells does not hold back the deletion of the next.
func TestProjectDeletionRecordsEveryEnvironmentWhileOneWaits(t *testing.T) {
	log := &stepLog{}
	plane := newDeliveryPlane(log)
	plane.envs["preview"] = "6f7a1a52-0000-4000-8000-000000000002"
	targets := newFakeDeleteEnvTargetStore()
	targets.targets = []store.EnvironmentTarget{
		{TenantID: "tn-1", ProjectID: "web", Environment: "production"},
		{TenantID: "tn-1", ProjectID: "web", Environment: "preview"},
	}
	deleter := projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore: newFakeDeleteBuildStore(), EnvTargetStore: targets, ProjectStore: &fakeDeleteProjectStore{},
		Locker: &fakeDeleteLocker{}, GitOps: loggedGitOps{log}, Environments: loggedEnvironments{log},
		Retirement: plane.retirement(),
	})
	whole := productionDelete
	whole.Environment = ""

	if _, err := deleter.Delete(context.Background(), whole); !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("delete = %v, want it waiting on the cells", err)
	}

	if len(plane.marked) != 2 {
		t.Fatalf("marked %v, want both environments", plane.marked)
	}
}
