// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbconv"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresProjectDeletionStore stores project deletion operations (migration 000088,
// #1011). Request, Get, ListActive, ActiveFor and ProjectRegistryRepositories run on the
// request pool under the caller's tenant; ClaimDue and Counts run on the cross-tenant pool
// of the deletion worker; the others name the tenant and run on either.
type PostgresProjectDeletionStore struct {
	DB db.DBTX
}

// Request starts the deletion, or returns the one already running for the same project
// and environment.
func (s *PostgresProjectDeletionStore) Request(ctx context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	environments := in.Environments
	if environments == nil {
		environments = []string{}
	}
	row, err := generated.New().RequestProjectDeletion(ctx, db.Generated(s.DB), generated.RequestProjectDeletionParams{
		TenantID: in.TenantID, ProjectID: in.ProjectID, ProjectName: in.ProjectName,
		Environment: in.Environment, Environments: environments,
		RequestedBy: in.RequestedBy, CorrelationID: in.CorrelationID,
	})
	if err != nil {
		return ports.ProjectDeletion{}, fmt.Errorf("project deletion store: request the deletion of %s: %w", in.ProjectName, err)
	}
	return projectDeletionFromRow(row), nil
}

// Get returns the tenant's deletion with the id, or nil when the tenant has none: an id
// that is not a UUID is no deletion of the tenant either.
func (s *PostgresProjectDeletionStore) Get(ctx context.Context, tenantID, id string) (*ports.ProjectDeletion, error) {
	var uuid pgtype.UUID
	if err := uuid.Scan(id); err != nil {
		return nil, nil
	}
	row, err := generated.New().GetProjectDeletion(ctx, db.Generated(s.DB), generated.GetProjectDeletionParams{TenantID: tenantID, ID: uuid})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("project deletion store: get %s: %w", id, err)
	}
	d := projectDeletionFromRow(row)
	return &d, nil
}

// ListActive returns the deletions still running in the tenant.
func (s *PostgresProjectDeletionStore) ListActive(ctx context.Context, tenantID string) ([]ports.ProjectDeletion, error) {
	rows, err := generated.New().ListActiveProjectDeletions(ctx, db.Generated(s.DB), tenantID)
	if err != nil {
		return nil, fmt.Errorf("project deletion store: list the running deletions: %w", err)
	}
	out := make([]ports.ProjectDeletion, 0, len(rows))
	for _, r := range rows {
		out = append(out, projectDeletionFromRow(r))
	}
	return out, nil
}

// ActiveFor returns the running deletion that covers the project's environment (an empty
// environment: any running deletion of the project), or nil.
func (s *PostgresProjectDeletionStore) ActiveFor(ctx context.Context, tenantID, projectName, environment string) (*ports.ProjectDeletion, error) {
	row, err := generated.New().ActiveProjectDeletionFor(ctx, db.Generated(s.DB), generated.ActiveProjectDeletionForParams{
		TenantID: tenantID, ProjectName: projectName, Environment: environment,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("project deletion store: the running deletion of %s: %w", projectName, err)
	}
	d := projectDeletionFromRow(row)
	return &d, nil
}

// ProjectBeingDeleted says whether a deletion of the project, or of the environment, runs.
func (s *PostgresProjectDeletionStore) ProjectBeingDeleted(ctx context.Context, tenantID, project, environment string) (bool, error) {
	d, err := s.ActiveFor(ctx, tenantID, project, environment)
	if err != nil {
		return false, err
	}
	return d != nil, nil
}

// ClaimDue takes up to batch due deletions no worker holds, holds them for lease, and
// counts the attempt.
func (s *PostgresProjectDeletionStore) ClaimDue(ctx context.Context, batch int32, lease time.Duration) ([]ports.ProjectDeletion, error) {
	rows, err := generated.New().ClaimDueProjectDeletions(ctx, db.Generated(s.DB), generated.ClaimDueProjectDeletionsParams{
		LeaseSeconds: lease.Seconds(), Batch: batch,
	})
	if err != nil {
		return nil, fmt.Errorf("project deletion store: claim the due deletions: %w", err)
	}
	out := make([]ports.ProjectDeletion, 0, len(rows))
	for _, r := range rows {
		out = append(out, projectDeletionFromRow(r))
	}
	return out, nil
}

// SetStep records the step the deletion is at.
func (s *PostgresProjectDeletionStore) SetStep(ctx context.Context, d ports.ProjectDeletion, step string) error {
	id, err := deletionUUID(d.ID)
	if err != nil {
		return err
	}
	if err := generated.New().SetProjectDeletionStep(ctx, db.Generated(s.DB), generated.SetProjectDeletionStepParams{
		Step: step, TenantID: d.TenantID, ID: id,
	}); err != nil {
		return fmt.Errorf("project deletion store: record step %s of %s: %w", step, d.ID, err)
	}
	return nil
}

// Defer records a failed attempt and when to try again.
func (s *PostgresProjectDeletionStore) Defer(ctx context.Context, d ports.ProjectDeletion, next time.Time, lastError string) error {
	id, err := deletionUUID(d.ID)
	if err != nil {
		return err
	}
	if err := generated.New().DeferProjectDeletion(ctx, db.Generated(s.DB), generated.DeferProjectDeletionParams{
		LastError: lastError, NextAttemptAt: dbconv.TimeToTimestamptz(next), TenantID: d.TenantID, ID: id,
	}); err != nil {
		return fmt.Errorf("project deletion store: defer %s: %w", d.ID, err)
	}
	return nil
}

// Complete marks the deletion deleted.
func (s *PostgresProjectDeletionStore) Complete(ctx context.Context, d ports.ProjectDeletion) error {
	id, err := deletionUUID(d.ID)
	if err != nil {
		return err
	}
	if err := generated.New().CompleteProjectDeletion(ctx, db.Generated(s.DB), generated.CompleteProjectDeletionParams{
		TenantID: d.TenantID, ID: id,
	}); err != nil {
		return fmt.Errorf("project deletion store: complete %s: %w", d.ID, err)
	}
	return nil
}

// Counts returns how many deletions run, across tenants, and the age of the oldest.
func (s *PostgresProjectDeletionStore) Counts(ctx context.Context) (int64, time.Duration, error) {
	row, err := generated.New().CountActiveProjectDeletions(ctx, db.Generated(s.DB))
	if err != nil {
		return 0, 0, fmt.Errorf("project deletion store: count the running deletions: %w", err)
	}
	return row.Active, time.Duration(row.OldestAgeSeconds * float64(time.Second)), nil
}

// ProjectRegistryRepositories returns the repositories, under the registry prefix, that the
// project's builds pushed to and no other live project of the tenant pushed to.
func (s *PostgresProjectDeletionStore) ProjectRegistryRepositories(ctx context.Context, tenantID, projectName, projectID string) ([]string, error) {
	paths, err := generated.New().ProjectRegistryRepositories(ctx, db.Generated(s.DB), generated.ProjectRegistryRepositoriesParams{
		TenantID: tenantID, ProjectName: projectName, ProjectID: projectID,
	})
	if err != nil {
		return nil, fmt.Errorf("project deletion store: the image repositories of %s: %w", projectName, err)
	}
	return paths, nil
}

// ProjectBuildsWithoutApps counts the succeeded builds, of the project or of a live project
// whose repositories could share its paths, that pushed to a repository the deletion cannot
// name.
func (s *PostgresProjectDeletionStore) ProjectBuildsWithoutApps(ctx context.Context, tenantID, projectName, projectID string) (int, error) {
	n, err := generated.New().ProjectBuildsWithoutApps(ctx, db.Generated(s.DB), generated.ProjectBuildsWithoutAppsParams{
		TenantID: tenantID, ProjectName: projectName, ProjectID: projectID,
	})
	if err != nil {
		return 0, fmt.Errorf("project deletion store: the builds of %s that record no app: %w", projectName, err)
	}
	return int(n), nil
}

func deletionUUID(id string) (pgtype.UUID, error) {
	var u pgtype.UUID
	if err := u.Scan(id); err != nil {
		return u, fmt.Errorf("project deletion store: id %q is not a UUID: %w", id, err)
	}
	return u, nil
}

func projectDeletionFromRow(r generated.ProjectDeletion) ports.ProjectDeletion {
	d := ports.ProjectDeletion{
		ID: pgtypeUUIDToString(r.ID), TenantID: r.TenantID, ProjectID: r.ProjectID,
		ProjectName: r.ProjectName, Environment: r.Environment, Environments: r.Environments,
		State: r.State, Step: r.Step, Attempts: int(r.Attempts), LastError: r.LastError,
		NextAttemptAt: r.NextAttemptAt.Time, RequestedBy: r.RequestedBy, CorrelationID: r.CorrelationID,
		RequestedAt: r.RequestedAt.Time, UpdatedAt: r.UpdatedAt.Time,
	}
	if r.CompletedAt.Valid {
		t := r.CompletedAt.Time
		d.CompletedAt = &t
	}
	return d
}

// PostgresRegistryRepositoryQueue stores the tenant image repositories waiting to be
// deleted (migration 000088, #1018). It runs on the cross-tenant pool of the registry loop;
// QueueTeam runs inside a team purge's transaction.
type PostgresRegistryRepositoryQueue struct {
	DB db.DBTX
}

// QueueTeam queues every repository the teams' builds pushed to. tx is the team purge's
// transaction, so the queue and the purge commit together.
func (q *PostgresRegistryRepositoryQueue) QueueTeam(ctx context.Context, tx generated.DBTX, tenantIDs []string) (int64, error) {
	n, err := generated.New().QueueTeamRegistryRepositories(ctx, tx, tenantIDs)
	if err != nil {
		return 0, fmt.Errorf("registry queue: queue the repositories of %d teams: %w", len(tenantIDs), err)
	}
	return n, nil
}

// SweepCandidates returns repositories whose project the database confirms deleted and
// that were not deleted since their last push, older than settle.
func (q *PostgresRegistryRepositoryQueue) SweepCandidates(ctx context.Context, settle time.Duration, batch int32) ([]ports.QueuedRegistryRepository, error) {
	rows, err := generated.New().SweepDeletedProjectRepositories(ctx, db.Generated(q.DB), generated.SweepDeletedProjectRepositoriesParams{
		SettleSeconds: settle.Seconds(), Batch: batch,
	})
	if err != nil {
		return nil, fmt.Errorf("registry queue: find the repositories of deleted projects: %w", err)
	}
	out := make([]ports.QueuedRegistryRepository, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.QueuedRegistryRepository{RepositoryPath: r.RepositoryPath, TenantID: r.TenantID, ProjectName: r.ProjectName})
	}
	return out, nil
}

// Queue queues one repository.
func (q *PostgresRegistryRepositoryQueue) Queue(ctx context.Context, r ports.QueuedRegistryRepository, reason string) error {
	if err := generated.New().QueueRegistryRepository(ctx, db.Generated(q.DB), generated.QueueRegistryRepositoryParams{
		RepositoryPath: r.RepositoryPath, TenantID: r.TenantID, ProjectName: r.ProjectName, Reason: reason,
	}); err != nil {
		return fmt.Errorf("registry queue: queue %s: %w", r.RepositoryPath, err)
	}
	return nil
}

// ClaimDue takes up to batch due repositories and moves their next attempt past lease.
func (q *PostgresRegistryRepositoryQueue) ClaimDue(ctx context.Context, batch int32, lease time.Duration) ([]ports.QueuedRegistryRepository, error) {
	rows, err := generated.New().ClaimDueRegistryRepositoryDeletions(ctx, db.Generated(q.DB), generated.ClaimDueRegistryRepositoryDeletionsParams{
		LeaseSeconds: lease.Seconds(), Batch: batch,
	})
	if err != nil {
		return nil, fmt.Errorf("registry queue: claim the due repositories: %w", err)
	}
	out := make([]ports.QueuedRegistryRepository, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.QueuedRegistryRepository{
			RepositoryPath: r.RepositoryPath, TenantID: r.TenantID, ProjectName: r.ProjectName,
			Reason: r.Reason, Attempts: int(r.Attempts),
		})
	}
	return out, nil
}

// InUse reports whether a build of a live project of the tenant pushed to the repository.
func (q *PostgresRegistryRepositoryQueue) InUse(ctx context.Context, r ports.QueuedRegistryRepository) (bool, error) {
	inUse, err := generated.New().RegistryRepositoryInUse(ctx, db.Generated(q.DB), generated.RegistryRepositoryInUseParams{
		TenantID: r.TenantID, RepositoryPath: r.RepositoryPath,
	})
	if err != nil {
		return false, fmt.Errorf("registry queue: whether a live project uses %s: %w", r.RepositoryPath, err)
	}
	return inUse, nil
}

// MarkDeleted records that the repository is gone.
func (q *PostgresRegistryRepositoryQueue) MarkDeleted(ctx context.Context, r ports.QueuedRegistryRepository) error {
	if err := generated.New().MarkRegistryRepositoryDeleted(ctx, db.Generated(q.DB), generated.MarkRegistryRepositoryDeletedParams{
		TenantID: r.TenantID, RepositoryPath: r.RepositoryPath,
	}); err != nil {
		return fmt.Errorf("registry queue: mark %s deleted: %w", r.RepositoryPath, err)
	}
	return nil
}

// Drop takes a repository a live project uses off the queue without deleting it.
func (q *PostgresRegistryRepositoryQueue) Drop(ctx context.Context, r ports.QueuedRegistryRepository) error {
	if err := generated.New().DropRegistryRepositoryDeletion(ctx, db.Generated(q.DB), generated.DropRegistryRepositoryDeletionParams{
		TenantID: r.TenantID, RepositoryPath: r.RepositoryPath,
	}); err != nil {
		return fmt.Errorf("registry queue: drop %s: %w", r.RepositoryPath, err)
	}
	return nil
}

// Defer records a failed delete and when to try again.
func (q *PostgresRegistryRepositoryQueue) Defer(ctx context.Context, r ports.QueuedRegistryRepository, next time.Time, lastError string) error {
	if err := generated.New().DeferRegistryRepositoryDeletion(ctx, db.Generated(q.DB), generated.DeferRegistryRepositoryDeletionParams{
		LastError: lastError, NextAttemptAt: dbconv.TimeToTimestamptz(next),
		TenantID: r.TenantID, RepositoryPath: r.RepositoryPath,
	}); err != nil {
		return fmt.Errorf("registry queue: defer %s: %w", r.RepositoryPath, err)
	}
	return nil
}
