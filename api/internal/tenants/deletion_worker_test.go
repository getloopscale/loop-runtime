// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenants

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// fakeTenant is one tenant as the worker's stores see it.
type fakeTenant struct {
	mu        sync.Mutex
	claimed   []ports.TenantDeletionClaim
	projects  []ports.TenantProjectRef
	active    []ports.ProjectDeletion
	scheduled []ports.ProjectDeletionRequest
	crGone    bool
	crDeletes int
	purges    int
	deferred  []ports.TenantDeletionBlocker
	nexts     []time.Time
	steps     []string
	purgeErr  error
	schedErr  error
}

func (f *fakeTenant) ClaimDue(context.Context, int32, time.Duration) ([]ports.TenantDeletionClaim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.claimed
	f.claimed = nil
	return c, nil
}

func (f *fakeTenant) SetStep(_ context.Context, _ ports.TenantDeletionClaim, step string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, step)
	return nil
}

func (f *fakeTenant) Defer(_ context.Context, _ ports.TenantDeletionClaim, next time.Time, b ports.TenantDeletionBlocker) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deferred = append(f.deferred, b)
	f.nexts = append(f.nexts, next)
	return nil
}

func (f *fakeTenant) ListProjects(context.Context, string) ([]ports.TenantProjectRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ports.TenantProjectRef(nil), f.projects...), nil
}

func (f *fakeTenant) Purge(context.Context, ports.TenantDeletionClaim) (ports.TenantPurgeCounts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.purgeErr != nil {
		return nil, f.purgeErr
	}
	f.purges++
	return ports.TenantPurgeCounts{"tenants": 1}, nil
}

func (f *fakeTenant) Schedule(_ context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.schedErr != nil {
		return ports.ProjectDeletion{}, f.schedErr
	}
	f.scheduled = append(f.scheduled, in)
	return ports.ProjectDeletion{ProjectName: in.ProjectName}, nil
}

func (f *fakeTenant) ListActive(context.Context, string) ([]ports.ProjectDeletion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ports.ProjectDeletion(nil), f.active...), nil
}

func (f *fakeTenant) DeleteTenant(context.Context, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.crDeletes++
	return f.crGone, nil
}

func workerFor(f *fakeTenant) *DeletionWorker {
	return &DeletionWorker{Queue: f, Projects: f, Tenant: f, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func claimOf(id string) ports.TenantDeletionClaim {
	return ports.TenantDeletionClaim{TenantID: id, RequestedBy: "owner@example.com", Reason: "user_request", Attempts: 1, LeaseToken: "00000000-0000-0000-0000-000000000001"}
}

func runOnce(t *testing.T, f *fakeTenant) {
	t.Helper()
	f.claimed = []ports.TenantDeletionClaim{claimOf("tn-a")}
	if err := workerFor(f).RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
}

func TestATenantDeletionOpensADeletionOfEveryProjectAndWaitsForThem(t *testing.T) {
	f := &fakeTenant{projects: []ports.TenantProjectRef{{ID: "p-1", Name: "web"}, {ID: "p-2", Name: "jobs"}}}
	runOnce(t, f)

	if len(f.scheduled) != 2 {
		t.Fatalf("scheduled %d project deletions, want 2: %+v", len(f.scheduled), f.scheduled)
	}
	for _, s := range f.scheduled {
		if s.TenantID != "tn-a" || s.Environment != "" || s.RequestedBy != requestedByTenantDeletion {
			t.Errorf("project deletion %+v: want the whole project of tn-a, asked by the tenant deletion", s)
		}
	}
	if f.crDeletes != 0 || f.purges != 0 {
		t.Fatalf("with projects left: %d Tenant deletes and %d purges, want none", f.crDeletes, f.purges)
	}
	if len(f.deferred) != 1 {
		t.Fatalf("deferred %d times, want once (waiting): %v", len(f.deferred), f.deferred)
	}
}

func TestATenantDeletionWaitsForTheRunningProjectDeletions(t *testing.T) {
	f := &fakeTenant{active: []ports.ProjectDeletion{{ProjectName: "web", State: ports.ProjectDeletionDeleting}}}
	runOnce(t, f)
	if f.crDeletes != 0 || f.purges != 0 || len(f.deferred) != 1 {
		t.Fatalf("with a project deletion running: %d Tenant deletes, %d purges, deferred %v; want only a wait", f.crDeletes, f.purges, f.deferred)
	}
}

func TestATenantDeletionWaitsForTheTenantObjectBeforeThePurge(t *testing.T) {
	f := &fakeTenant{}
	runOnce(t, f)
	if f.crDeletes != 1 || f.purges != 0 || len(f.deferred) != 1 {
		t.Fatalf("with the Tenant object still there: %d Tenant deletes, %d purges, deferred %v; want one delete and a wait", f.crDeletes, f.purges, f.deferred)
	}
}

func TestATenantDeletionPurgesOnceNothingIsLeft(t *testing.T) {
	f := &fakeTenant{crGone: true}
	runOnce(t, f)
	if f.purges != 1 || len(f.deferred) != 0 {
		t.Fatalf("%d purges, deferred %v; want one purge and no defer", f.purges, f.deferred)
	}
	if want := []string{StepProjects, StepTenantObject, StepPurge}; fmt.Sprint(f.steps) != fmt.Sprint(want) {
		t.Fatalf("steps %v, want %v", f.steps, want)
	}
}

func TestATenantDeletionWhoseLeaseWasTakenOverStopsWithoutDeferring(t *testing.T) {
	f := &fakeTenant{crGone: true, purgeErr: fmt.Errorf("purge: %w", ports.ErrTenantDeletionLeaseLost)}
	runOnce(t, f)
	if len(f.deferred) != 0 {
		t.Fatalf("deferred %v: a worker that lost the lease must not touch the deletion again", f.deferred)
	}
}

// An unexpected failure is recorded for the owner as an internal error that is retried, with
// no detail of it: the full error goes to the worker's log (#2002).
func TestAFailedTenantDeletionAttemptIsDeferredAsAnInternalError(t *testing.T) {
	f := &fakeTenant{projects: []ports.TenantProjectRef{{ID: "p-1", Name: "web"}}, schedErr: errors.New("database is down at 10.0.0.7")}
	runOnce(t, f)
	if len(f.deferred) != 1 {
		t.Fatalf("deferred %v, want the failure once", f.deferred)
	}
	b := f.deferred[0]
	if b.Kind != ports.TenantDeletionFailed || b.Code != ports.DeletionBlockedInternal || b.Message == "" || strings.Contains(b.Message, "10.0.0.7") {
		t.Fatalf("recorded %+v, want an internal error without the failure's detail", b)
	}
}

// What the purge refuses on is recorded with the code the owner reads: a live subscription
// and a custom domain are failures to act on; usage not yet reported to Stripe and a
// subscription that ends with its period are waits, looked at again without backoff (#2002).
func TestWhatThePurgeRefusesOnIsRecordedForTheOwner(t *testing.T) {
	for err, want := range map[error]ports.TenantDeletionBlocker{
		ports.ErrTenantHoldsLiveSubscription: {Kind: ports.TenantDeletionFailed, Code: ports.DeletionBlockedLiveSubscription},
		ports.ErrTenantStillHasDomains:       {Kind: ports.TenantDeletionFailed, Code: ports.DeletionBlockedCustomDomains},
		ports.ErrTenantHasUnreportedUsage:    {Kind: ports.TenantDeletionWaiting, Code: ports.DeletionBlockedUnreportedUsage},
		ports.ErrTenantSubscriptionEnding:    {Kind: ports.TenantDeletionWaiting, Code: ports.DeletionBlockedSubscriptionEnding},
		ports.ErrTenantStillHasProjects:      {Kind: ports.TenantDeletionWaiting, Code: ports.DeletionBlockedProjectCreated},
	} {
		f := &fakeTenant{crGone: true, purgeErr: fmt.Errorf("purge: %w", err)}
		before := time.Now()
		runOnce(t, f)
		if len(f.deferred) != 1 || f.deferred[0].Kind != want.Kind || f.deferred[0].Code != want.Code || f.deferred[0].Message == "" {
			t.Fatalf("on %v recorded %+v, want %s %s with a message", err, f.deferred, want.Kind, want.Code)
		}
		if want.Kind == ports.TenantDeletionWaiting && f.nexts[0].Sub(before) > deletionWait+time.Second {
			t.Errorf("on %v the next look is %v away, want the wait of %v", err, f.nexts[0].Sub(before), deletionWait)
		}
	}
	f := &fakeTenant{projects: []ports.TenantProjectRef{{ID: "p-1", Name: "web"}}}
	runOnce(t, f)
	if len(f.deferred) != 1 || f.deferred[0].Code != ports.DeletionBlockedProjects || f.deferred[0].Kind != ports.TenantDeletionWaiting {
		t.Fatalf("with a project to delete recorded %+v, want a wait on %s", f.deferred, ports.DeletionBlockedProjects)
	}
	f = &fakeTenant{}
	runOnce(t, f)
	if len(f.deferred) != 1 || f.deferred[0].Code != ports.DeletionBlockedTenantObject {
		t.Fatalf("with the Tenant object still there recorded %+v, want a wait on %s", f.deferred, ports.DeletionBlockedTenantObject)
	}
}

func TestTheTenantDeletionBackoffDoublesUpToItsCeiling(t *testing.T) {
	for attempts, want := range map[int]time.Duration{1: 10 * time.Second, 2: 20 * time.Second, 4: 80 * time.Second, 50: 15 * time.Minute} {
		if got := deletionBackoff(attempts); got != want {
			t.Errorf("deletionBackoff(%d) = %v, want %v", attempts, got, want)
		}
	}
}

// Without a delivery plane a deleted team has no projects and no Tenant object, and goes
// straight to the purge; a project found there is a defect, and the attempt fails.
func TestWithoutADeliveryPlaneATeamGoesStraightToThePurge(t *testing.T) {
	f := &fakeTenant{claimed: []ports.TenantDeletionClaim{claimOf("tn-a")}}
	w := &DeletionWorker{Queue: f, Projects: NoDeliveryPlane{}, Tenant: NoDeliveryPlane{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.purges != 1 || len(f.deferred) != 0 {
		t.Fatalf("%d purges, deferred %v; want one purge", f.purges, f.deferred)
	}

	f = &fakeTenant{claimed: []ports.TenantDeletionClaim{claimOf("tn-b")}, projects: []ports.TenantProjectRef{{ID: "p-1", Name: "web"}}}
	w.Queue = f
	if err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.purges != 0 || len(f.deferred) != 1 {
		t.Fatalf("with a project: %d purges, deferred %v; want a failed attempt", f.purges, f.deferred)
	}
}
