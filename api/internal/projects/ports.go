// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package projects is the project feature: creating, listing and deleting a
// tenant's projects. Its handlers live in projectshttp.
package projects

import "context"

// ProjectDeleteInput is the input for deleting a project.
type ProjectDeleteInput struct {
	TenantID    string
	ProjectID   string
	ProjectName string
	Environment string // empty = all environments
	// Environments are the environments read when the delete was asked; a retry deletes
	// them with whatever targets still exist.
	Environments  []string
	DeletedBy     string
	CorrelationID string
	// DeletionID is the project deletion this attempt carries out (project_deletions.id). The
	// deletion of an environment registered for delivery is recorded in the outbox under an
	// operation derived from it, the same on every attempt.
	DeletionID string
	// Progress, when set, is told each step as the deletion reaches it.
	Progress func(step string)
}

// ProjectDeleteOutput is the result of project deletion.
type ProjectDeleteOutput struct {
	ProjectName         string   `json:"project"`
	DeletedEnvironments []string `json:"deleted_environments"`
	CancelledBuilds     int      `json:"cancelled_builds"`
}

// Deleter abstracts project deletion orchestration (DIP). ProjectDeleter is the
// production implementation; the handlers depend on this port only.
type Deleter interface {
	Delete(ctx context.Context, req ProjectDeleteInput) (*ProjectDeleteOutput, error)
}
