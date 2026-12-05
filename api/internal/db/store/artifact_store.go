// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/artifacts"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
)

// ArtifactStoreSqlc keeps shared artifacts (tables artifacts and artifact_invites)
// for the caller's tenant. It runs on the request pool, scoped to the tenant
// in the context.
type ArtifactStoreSqlc struct {
	pool db.DBTX
	q    *generated.Queries
}

var _ artifacts.Store = (*ArtifactStoreSqlc)(nil)

// NewArtifactStoreSqlc builds the store over the tenant-scoped request pool.
func NewArtifactStoreSqlc(pool db.DBTX) *ArtifactStoreSqlc {
	return &ArtifactStoreSqlc{pool: pool, q: generated.New()}
}

// Create records a published artifact.
func (s *ArtifactStoreSqlc) Create(ctx context.Context, r artifacts.Artifact) error {
	err := s.q.InsertArtifact(ctx, db.Generated(s.pool), generated.InsertArtifactParams{
		ID: r.ID, TenantID: r.TenantID, AuthorID: r.AuthorID, AuthorEmail: r.AuthorEmail,
		Title: r.Title, Visibility: string(r.Visibility), Version: int32(r.Version),
		SizeBytes: r.SizeBytes, FileCount: int32(r.FileCount),
	})
	if err != nil {
		return fmt.Errorf("record artifact %s: %w", r.ID, err)
	}
	return nil
}

// Get reads one artifact of the tenant, with its invites.
func (s *ArtifactStoreSqlc) Get(ctx context.Context, tenantID, id string) (artifacts.Artifact, error) {
	row, err := s.q.GetArtifact(ctx, db.Generated(s.pool), generated.GetArtifactParams{TenantID: tenantID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return artifacts.Artifact{}, artifacts.ErrNotFound
	}
	if err != nil {
		return artifacts.Artifact{}, fmt.Errorf("read artifact %s: %w", id, err)
	}
	invites, err := s.q.ListArtifactInvites(ctx, db.Generated(s.pool), generated.ListArtifactInvitesParams{TenantID: tenantID, ArtifactID: id})
	if err != nil {
		return artifacts.Artifact{}, fmt.Errorf("read the invites of artifact %s: %w", id, err)
	}
	return artifactOf(row, invites), nil
}

// ListByAuthor returns the author's artifacts, most recently changed first.
// The list carries no invites; Get does.
func (s *ArtifactStoreSqlc) ListByAuthor(ctx context.Context, tenantID, authorID string) ([]artifacts.Artifact, error) {
	rows, err := s.q.ListArtifactsByAuthor(ctx, db.Generated(s.pool), generated.ListArtifactsByAuthorParams{TenantID: tenantID, AuthorID: authorID})
	if err != nil {
		return nil, fmt.Errorf("list the artifacts of %s: %w", authorID, err)
	}
	out := make([]artifacts.Artifact, 0, len(rows))
	for _, row := range rows {
		out = append(out, artifactOf(row, nil))
	}
	return out, nil
}

// SetVersion moves the artifact from version from to version to.
func (s *ArtifactStoreSqlc) SetVersion(ctx context.Context, tenantID, id string, from, to int, sizeBytes int64, fileCount int) error {
	n, err := s.q.SetArtifactVersion(ctx, db.Generated(s.pool), generated.SetArtifactVersionParams{
		TenantID: tenantID, ID: id, Version: int32(from), Version_2: int32(to),
		SizeBytes: sizeBytes, FileCount: int32(fileCount),
	})
	if err != nil {
		return fmt.Errorf("move artifact %s to version %d: %w", id, to, err)
	}
	if n == 0 {
		if _, err := s.Get(ctx, tenantID, id); err != nil {
			return err
		}
		return artifacts.ErrVersionMoved
	}
	return nil
}

// Update changes the title and the visibility.
func (s *ArtifactStoreSqlc) Update(ctx context.Context, tenantID, id, title string, visibility artifacts.Visibility) error {
	n, err := s.q.UpdateArtifact(ctx, db.Generated(s.pool), generated.UpdateArtifactParams{
		TenantID: tenantID, ID: id, Title: title, Visibility: string(visibility),
	})
	if err != nil {
		return fmt.Errorf("update artifact %s: %w", id, err)
	}
	if n == 0 {
		return artifacts.ErrNotFound
	}
	return nil
}

// SetInvites replaces the invited emails in one transaction, so a reader sees
// the old list or the new one, never a mix.
func (s *ArtifactStoreSqlc) SetInvites(ctx context.Context, tenantID, id string, emails []string) error {
	adapter, ok := s.pool.(*db.PgxAdapter)
	if !ok || adapter.Pool == nil {
		return fmt.Errorf("artifact store: replacing invites needs a pgx pool to run atomically, got DBTX %T", s.pool)
	}
	tx, err := adapter.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("artifact store: begin the invites transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit
	q := db.Generated(&db.PgxTxAdapter{Tx: tx})

	n, err := s.q.TouchArtifact(ctx, q, generated.TouchArtifactParams{TenantID: tenantID, ID: id})
	if err != nil {
		return fmt.Errorf("lock artifact %s: %w", id, err)
	}
	if n == 0 {
		return artifacts.ErrNotFound
	}
	if err := s.q.DeleteArtifactInvites(ctx, q, generated.DeleteArtifactInvitesParams{TenantID: tenantID, ArtifactID: id}); err != nil {
		return fmt.Errorf("clear the invites of artifact %s: %w", id, err)
	}
	for _, email := range emails {
		if err := s.q.InsertArtifactInvite(ctx, q, generated.InsertArtifactInviteParams{ArtifactID: id, TenantID: tenantID, Email: email}); err != nil {
			return fmt.Errorf("invite %s to artifact %s: %w", email, id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("artifact store: commit the invites of artifact %s: %w", id, err)
	}
	return nil
}

// Delete removes the artifact; its invites go with it (ON DELETE CASCADE).
func (s *ArtifactStoreSqlc) Delete(ctx context.Context, tenantID, id string) error {
	n, err := s.q.DeleteArtifact(ctx, db.Generated(s.pool), generated.DeleteArtifactParams{TenantID: tenantID, ID: id})
	if err != nil {
		return fmt.Errorf("delete artifact %s: %w", id, err)
	}
	if n == 0 {
		return artifacts.ErrNotFound
	}
	return nil
}

// CountByTenant counts the tenant's artifacts, for the "artifacts" plan limit.
func (s *ArtifactStoreSqlc) CountByTenant(ctx context.Context, tenantID string) (int, error) {
	n, err := s.q.CountArtifactsByTenant(ctx, db.Generated(s.pool), tenantID)
	if err != nil {
		return 0, fmt.Errorf("count the artifacts of tenant %s: %w", tenantID, err)
	}
	return int(n), nil
}

// ArtifactFinderSqlc opens an artifact by id across tenants. It must be built over
// the cross-tenant worker pool: on the request pool it sees only the
// caller's own tenant.
type ArtifactFinderSqlc struct {
	pool db.DBTX
	q    *generated.Queries
}

var _ artifacts.Finder = (*ArtifactFinderSqlc)(nil)

// NewArtifactFinderSqlc builds the finder over the worker pool.
func NewArtifactFinderSqlc(workerPool db.DBTX) *ArtifactFinderSqlc {
	return &ArtifactFinderSqlc{pool: workerPool, q: generated.New()}
}

// Find reads the artifact and its invites.
func (f *ArtifactFinderSqlc) Find(ctx context.Context, id string) (artifacts.Artifact, error) {
	row, err := f.q.FindArtifactAcrossTenants(ctx, db.Generated(f.pool), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return artifacts.Artifact{}, artifacts.ErrNotFound
	}
	if err != nil {
		return artifacts.Artifact{}, fmt.Errorf("find artifact %s: %w", id, err)
	}
	invites, err := f.q.ListArtifactInvitesAcrossTenants(ctx, db.Generated(f.pool), id)
	if err != nil {
		return artifacts.Artifact{}, fmt.Errorf("read the invites of artifact %s: %w", id, err)
	}
	return artifactOf(row, invites), nil
}

func artifactOf(row generated.Artifact, invites []string) artifacts.Artifact {
	return artifacts.Artifact{
		ID: row.ID, TenantID: row.TenantID, AuthorID: row.AuthorID, AuthorEmail: row.AuthorEmail,
		Title: row.Title, Visibility: artifacts.Visibility(row.Visibility), Version: int(row.Version),
		SizeBytes: row.SizeBytes, FileCount: int(row.FileCount), Invites: invites,
		CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time,
	}
}
