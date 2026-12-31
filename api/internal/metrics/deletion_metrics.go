// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Project deletion off the request (#1011) and the tenant image repositories it deletes
// (#1018). A deletion never fails for good: the worker retries it, so a stuck one shows as
// a growing oldest age and a rising failure count on one step, not as a terminal state.
var (
	// ProjectDeletionsCompleted counts deletions the worker finished.
	ProjectDeletionsCompleted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "loop_runtime_project_deletions_completed_total",
		Help: "Project and environment deletions the deletion worker finished.",
	})

	// ProjectDeletionAttemptFailures counts failed attempts by the step they stopped at.
	ProjectDeletionAttemptFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_project_deletion_attempt_failures_total",
		Help: "Failed attempts of project deletions, by the step the attempt stopped at; each is retried.",
	}, []string{"step"})

	// ProjectDeletionsInProgress is how many deletions are running, across tenants.
	ProjectDeletionsInProgress = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_project_deletions_in_progress",
		Help: "Project and environment deletions not finished yet.",
	})

	// ProjectDeletionOldestAge is the age of the oldest running deletion.
	ProjectDeletionOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_project_deletion_oldest_age_seconds",
		Help: "Seconds since the oldest unfinished project deletion was asked for; 0 when none runs.",
	})

	// TenantDeletionsCompleted counts tenants the tenant deletion worker purged (#874).
	TenantDeletionsCompleted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "loop_runtime_tenant_deletions_completed_total",
		Help: "Tenants the tenant deletion worker purged after their grace period, with a tombstone written.",
	})

	// TenantDeletionAttemptFailures counts failed attempts of tenant deletions by the step
	// they stopped at. Waiting for the projects or the Tenant object to go is not a failure.
	TenantDeletionAttemptFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_tenant_deletion_attempt_failures_total",
		Help: "Failed attempts of tenant deletions, by the step the attempt stopped at; each is retried.",
	}, []string{"step"})

	// RegistryRepositoryDeletions counts what happened to each tenant image repository the
	// platform meant to delete: deleted, not_found (already gone), in_use (a live project
	// pushed to it, left alone), failed (retried), would_delete (the sweep in dry-run mode).
	RegistryRepositoryDeletions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_registry_repository_deletions_total",
		Help: "Tenant image repositories the platform deleted or meant to delete, by why (project, team, sweep) and what happened.",
	}, []string{"reason", "result"})
)
