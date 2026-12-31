// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"errors"
	"time"
)

// The states of a tenant's pending deletion (migration 000129, #874).
const (
	// TenantDeletionPending: the request waits out its grace period and can be restored.
	TenantDeletionPending = "pending"
	// TenantDeletionDeleting: a worker claimed it; it can no longer be restored.
	TenantDeletionDeleting = "deleting"
)

// ErrTenantDeletionLeaseLost says the worker's lease on a tenant deletion was taken over by
// another worker: the attempt stops and changes nothing more.
var ErrTenantDeletionLeaseLost = errors.New("the tenant deletion is held by another worker")

// ErrTenantStillHasProjects says the purge found a project the tenant still has: the worker
// goes back to deleting the projects.
var ErrTenantStillHasProjects = errors.New("the tenant still has projects")

// ErrTenantStillHasDomains says the purge found a custom domain left under the tenant once
// its projects were deleted. The project deletion removes them (#2001), so this is a defect:
// the attempt fails and is retried, and the purge does not remove them itself.
var ErrTenantStillHasDomains = errors.New("the tenant still has custom domains")

// ErrTenantHoldsLiveSubscription says the team is the last of its Account and the Account's
// subscription is still billed by Stripe: the purge would drop the platform's record of a
// subscription that keeps charging. The attempt fails until the subscription is cancelled.
var ErrTenantHoldsLiveSubscription = errors.New("the team is the last of an Account whose Stripe subscription is still live")

// TenantDeletionClaim is a tenant deletion a worker holds for one attempt. LeaseToken fences
// the attempt: every later statement names it.
type TenantDeletionClaim struct {
	TenantID    string
	RequestedBy string
	Reason      string
	Force       bool
	Attempts    int
	StartedAt   time.Time
	LeaseToken  string
}

// TenantProjectRef names one of a tenant's projects.
type TenantProjectRef struct {
	ID   string
	Name string
}

// TenantTombstone is what remains of a deleted tenant.
type TenantTombstone struct {
	TenantID  string
	DeletedAt time.Time
	Reason    string
}

// TenantPurgeCounts is how many rows of each kind the purge removed, by table.
type TenantPurgeCounts map[string]int64
