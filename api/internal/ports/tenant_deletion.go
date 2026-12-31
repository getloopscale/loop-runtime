// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"context"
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

// ErrTenantHasUnreportedUsage says the team has usage not yet reported to Stripe that the
// Account's subscription can still bill: the purge waits for the console's usage reporter,
// which joins each record to its team, so the record must outlive the report (#2002).
var ErrTenantHasUnreportedUsage = errors.New("the team has usage not yet reported to Stripe")

// ErrTenantSubscriptionEnding says the team is the last of its Account and the Account's
// subscription is cancelled at the end of its period: the purge waits for it to end, so the
// final period's usage is billed (#2002).
var ErrTenantSubscriptionEnding = errors.New("the Account's Stripe subscription ends with its current period")

// ErrLastTeamOfLiveSubscription is the refusal to schedule the deletion of the last team of an
// Account whose Stripe subscription still bills and will go on (#2002).
var ErrLastTeamOfLiveSubscription = errors.New("the team is the last of an Account whose Stripe subscription still bills")

// The kinds of a TenantDeletionBlocker.
const (
	// TenantDeletionWaiting: the deletion waits for something that ends on its own.
	TenantDeletionWaiting = "waiting"
	// TenantDeletionFailed: the attempt failed and is retried with backoff; some need the
	// owner or an operator to act.
	TenantDeletionFailed = "error"
)

// The codes of a TenantDeletionBlocker. They are a stability contract with the CLI and the
// dashboard, which read them from GET /api/v1/tenants/{id}/deletion.
const (
	DeletionBlockedProjects           = "PROJECTS_DELETING"
	DeletionBlockedTenantObject       = "TENANT_RESOURCES_DELETING"
	DeletionBlockedProjectCreated     = "PROJECT_CREATED_DURING_DELETION"
	DeletionBlockedUnreportedUsage    = "USAGE_NOT_REPORTED"
	DeletionBlockedLiveSubscription   = "LIVE_SUBSCRIPTION"
	DeletionBlockedSubscriptionEnding = "SUBSCRIPTION_ENDING"
	DeletionBlockedCustomDomains      = "CUSTOM_DOMAINS_LEFT"
	DeletionBlockedInternal           = "INTERNAL"
)

// TenantDeletionBlocker is why a tenant deletion's last attempt did not finish, in words the
// team's owner can read: the full error goes to the worker's log, never here.
type TenantDeletionBlocker struct {
	Kind    string    `json:"kind"`
	Code    string    `json:"code"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

// TenantDeletionScheduler records a team's deletion request against its Account's billing,
// which the request's tenant scope cannot see: the Account's subscription and its other teams
// (#2002). The requests of one Account's teams are serialized, so two teams deleted at once
// cannot both find the other still there.
type TenantDeletionScheduler interface {
	// ScheduleDeletion records the request, or returns the one already recorded for the team.
	// ErrLastTeamOfLiveSubscription when the team is the last of its Account not already being
	// deleted while the Account's Stripe subscription still bills and will go on.
	ScheduleDeletion(ctx context.Context, req DeletionRequest) (*DeletionRecord, error)
}

// TenantDeletionClaim is a tenant deletion a worker holds for one attempt. LeaseToken fences
// the attempt: every later statement names it.
type TenantDeletionClaim struct {
	TenantID          string
	RequestedBy       string
	RequestedByUserID string
	Reason            string
	Force             bool
	Attempts          int
	StartedAt         time.Time
	LeaseToken        string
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
	// RequestedByUserID is the identity of the user who asked for the deletion, empty when an
	// operator or the platform did (#2030).
	RequestedByUserID string
}

// TenantPurgeCounts is how many rows of each kind the purge removed, by table.
type TenantPurgeCounts map[string]int64
