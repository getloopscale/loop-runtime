// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import "time"

// Project deletion states (migration 000088, #1011). A deletion never ends in a failed
// state: the worker retries a failing step with backoff, and LastError says why it is still
// running.
const (
	ProjectDeletionDeleting = "deleting"
	ProjectDeletionDeleted  = "deleted"
)

// ProjectDeletion is one DELETE of a project, or of one of its environments, as the worker
// carries it out.
type ProjectDeletion struct {
	ID          string
	TenantID    string
	ProjectID   string
	ProjectName string
	// Environment is "" for the whole project.
	Environment string
	// Environments are the environments to delete, read when the delete was asked.
	Environments  []string
	State         string
	Step          string
	Attempts      int
	LastError     string
	NextAttemptAt time.Time
	RequestedBy   string
	CorrelationID string
	RequestedAt   time.Time
	UpdatedAt     time.Time
	CompletedAt   *time.Time
}

// ProjectDeletionRequest starts a deletion.
type ProjectDeletionRequest struct {
	TenantID      string
	ProjectID     string
	ProjectName   string
	Environment   string
	Environments  []string
	RequestedBy   string
	CorrelationID string
}

// QueuedRegistryRepository is a tenant image repository waiting to be deleted, by its path
// under the registry prefix (<tenant>/<project>-<app>).
type QueuedRegistryRepository struct {
	RepositoryPath string // <tenant>/<project id>/<app>
	TenantID       string
	// ProjectRef is the project id the repository belongs to (column project_name).
	ProjectRef string
	Reason     string
	Attempts   int
}

// Reasons a tenant image repository is queued for deletion.
const (
	RegistryDeletionSweep = "sweep"
)

// ProjectDeletionStatus is a deletion as the API shows it: the 202 of DELETE, GET
// /api/v1/project-deletions/{id}, and the "deletion" of a project being deleted.
type ProjectDeletionStatus struct {
	ID          string `json:"id"`
	Project     string `json:"project"`
	Environment string `json:"environment"`
	State       string `json:"state"`
	Step        string `json:"step"`
	Attempts    int    `json:"attempts"`
	// LastError is the error of the last failed attempt while the worker keeps retrying.
	LastError   string     `json:"last_error"`
	RequestedAt time.Time  `json:"requested_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	CompletedAt *time.Time `json:"completed_at"`
	StatusURL   string     `json:"status_url"`
}

// Status is the deletion as the API shows it.
func (d ProjectDeletion) Status() ProjectDeletionStatus {
	return ProjectDeletionStatus{
		ID: d.ID, Project: d.ProjectName, Environment: d.Environment, State: d.State, Step: d.Step,
		Attempts: d.Attempts, LastError: d.LastError, RequestedAt: d.RequestedAt, UpdatedAt: d.UpdatedAt,
		CompletedAt: d.CompletedAt, StatusURL: "/api/v1/project-deletions/" + d.ID,
	}
}
