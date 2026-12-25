// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

// memoryDeletions is the operations table on a clock the test moves.
type memoryDeletions struct {
	mu    sync.Mutex
	now   time.Time
	ops   map[string]*ports.ProjectDeletion
	steps []string
}

func (m *memoryDeletions) ClaimDue(_ context.Context, batch int32, _ time.Duration) ([]ports.ProjectDeletion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var due []ports.ProjectDeletion
	for _, d := range m.ops {
		if d.State == ports.ProjectDeletionDeleting && !d.NextAttemptAt.After(m.now) && int32(len(due)) < batch {
			d.Attempts++
			d.NextAttemptAt = m.now.Add(time.Hour) // the lease
			due = append(due, *d)
		}
	}
	return due, nil
}

func (m *memoryDeletions) SetStep(_ context.Context, d ports.ProjectDeletion, step string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops[d.ID].Step = step
	m.steps = append(m.steps, step)
	return nil
}

func (m *memoryDeletions) Defer(_ context.Context, d ports.ProjectDeletion, next time.Time, lastError string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops[d.ID].NextAttemptAt, m.ops[d.ID].LastError = next, lastError
	return nil
}

func (m *memoryDeletions) Complete(_ context.Context, d ports.ProjectDeletion) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	op := m.ops[d.ID]
	op.State, op.LastError = ports.ProjectDeletionDeleted, ""
	return nil
}

func (m *memoryDeletions) Counts(context.Context) (int64, time.Duration, error) { return 0, 0, nil }

// flakyCell is a tenant whose cell does not answer for the first failures attempts.
type flakyCell struct {
	failures int
	removed  []string
}

func (c *flakyCell) RemoveProjectEnvironments(_ context.Context, tenantID, project, environment string) error {
	if c.failures > 0 {
		c.failures--
		return errors.New("tenant tn-1: the cell-1 API server did not answer")
	}
	c.removed = append(c.removed, tenantID+":"+project+":"+environment)
	return nil
}
func (c *flakyCell) HasProjectEnvironment(context.Context, string, string, string) (bool, error) {
	return true, nil
}

func newWorker(queue *memoryDeletions, deleter projects.Deleter) *projects.DeletionWorker {
	return &projects.DeletionWorker{
		Queue: queue, Deleter: deleter,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { queue.mu.Lock(); defer queue.mu.Unlock(); return queue.now },
	}
}

// With a cell that does not answer, the deletion is retried with backoff, says why it is
// still running, and in the end takes the environments off the tenant, so the operator
// deletes the Applications, and deletes the project (#1011).
func TestDeletionWorkerFinishesAfterTheCellComesBack(t *testing.T) {
	cell := &flakyCell{failures: 2}
	projectStore := &fakeDeleteProjectStore{}
	targets := newFakeDeleteEnvTargetStore()
	targets.targets = []store.EnvironmentTarget{{TenantID: "tn-1", ProjectID: "web", Environment: "production"}}
	deleter := projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore: newFakeDeleteBuildStore(), EnvTargetStore: targets, ProjectStore: projectStore,
		Locker: &fakeDeleteLocker{}, GitOps: &fakeDeleteGitOps{}, Environments: cell,
	})
	start := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	queue := &memoryDeletions{now: start, ops: map[string]*ports.ProjectDeletion{
		"op-1": {ID: "op-1", TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web", State: ports.ProjectDeletionDeleting, NextAttemptAt: start},
	}}
	worker := newWorker(queue, deleter)

	var errorsSeen []string
	for i := 0; i < 20 && queue.ops["op-1"].State == ports.ProjectDeletionDeleting; i++ {
		if err := worker.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if e := queue.ops["op-1"].LastError; e != "" {
			errorsSeen = append(errorsSeen, e)
		}
		queue.now = queue.now.Add(10 * time.Minute)
	}

	op := queue.ops["op-1"]
	if op.State != ports.ProjectDeletionDeleted || op.Attempts != 3 {
		t.Fatalf("operation %+v: want deleted on the third attempt", op)
	}
	if len(errorsSeen) == 0 || !strings.Contains(errorsSeen[0], "did not answer") {
		t.Errorf("errors shown while retrying %v: want the cell's", errorsSeen)
	}
	if len(cell.removed) != 1 || cell.removed[0] != "tn-1:web:" {
		t.Errorf("tenant entries removed %v: want the project's", cell.removed)
	}
	if !projectStore.deleted {
		t.Error("the project row was kept")
	}
}

// A failed attempt waits longer each time, up to a bound.
func TestDeletionWorkerBacksOff(t *testing.T) {
	failing := deleterFunc(func(context.Context, projects.ProjectDeleteInput) (*projects.ProjectDeleteOutput, error) {
		return nil, errors.New("gitea unreachable")
	})
	start := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	queue := &memoryDeletions{now: start, ops: map[string]*ports.ProjectDeletion{
		"op-1": {ID: "op-1", TenantID: "tn-1", ProjectName: "web", State: ports.ProjectDeletionDeleting, NextAttemptAt: start},
	}}
	worker := newWorker(queue, failing)

	var waits []time.Duration
	for i := 0; i < 12; i++ {
		queue.now = queue.ops["op-1"].NextAttemptAt
		before := queue.now
		if err := worker.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		waits = append(waits, queue.ops["op-1"].NextAttemptAt.Sub(before))
	}

	if waits[0] < 5*time.Second || waits[0] > 30*time.Second {
		t.Errorf("first wait %v, want a few seconds", waits[0])
	}
	if waits[3] <= waits[0] {
		t.Errorf("waits %v do not grow", waits)
	}
	if last := waits[len(waits)-1]; last > 15*time.Minute {
		t.Errorf("wait after %d failures is %v, want at most 15m", len(waits), last)
	}
}

// The status shows the step the deletion is at.
func TestDeletionWorkerRecordsTheSteps(t *testing.T) {
	deleter := deleterFunc(func(_ context.Context, in projects.ProjectDeleteInput) (*projects.ProjectDeleteOutput, error) {
		in.Progress(projects.StepTenantEnvironments)
		in.Progress(projects.StepGitOpsPaths)
		return &projects.ProjectDeleteOutput{}, nil
	})
	start := time.Now()
	queue := &memoryDeletions{now: start, ops: map[string]*ports.ProjectDeletion{
		"op-1": {ID: "op-1", TenantID: "tn-1", ProjectName: "web", State: ports.ProjectDeletionDeleting, NextAttemptAt: start},
	}}

	if err := newWorker(queue, deleter).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(queue.steps, ","); got != "tenant_environments,gitops_paths" {
		t.Errorf("steps recorded %s", got)
	}
}

type deleterFunc func(context.Context, projects.ProjectDeleteInput) (*projects.ProjectDeleteOutput, error)

func (f deleterFunc) Delete(ctx context.Context, in projects.ProjectDeleteInput) (*projects.ProjectDeleteOutput, error) {
	return f(ctx, in)
}
