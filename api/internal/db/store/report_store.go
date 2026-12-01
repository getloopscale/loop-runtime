// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/reports"
)

// ReportStoreSqlc keeps shared reports (tables reports and report_invites)
// for the caller's tenant. It runs on the request pool, scoped to the tenant
// in the context.
type ReportStoreSqlc struct {
	pool db.DBTX
	q    *generated.Queries
}

var _ reports.Store = (*ReportStoreSqlc)(nil)

// NewReportStoreSqlc builds the store over the tenant-scoped request pool.
func NewReportStoreSqlc(pool db.DBTX) *ReportStoreSqlc {
	return &ReportStoreSqlc{pool: pool, q: generated.New()}
}

// Create records a published report.
func (s *ReportStoreSqlc) Create(ctx context.Context, r reports.Report) error {
	err := s.q.InsertReport(ctx, db.Generated(s.pool), generated.InsertReportParams{
		ID: r.ID, TenantID: r.TenantID, AuthorID: r.AuthorID, AuthorEmail: r.AuthorEmail,
		Title: r.Title, Visibility: string(r.Visibility), Version: int32(r.Version),
		SizeBytes: r.SizeBytes, FileCount: int32(r.FileCount),
	})
	if err != nil {
		return fmt.Errorf("record report %s: %w", r.ID, err)
	}
	return nil
}

// Get reads one report of the tenant, with its invites.
func (s *ReportStoreSqlc) Get(ctx context.Context, tenantID, id string) (reports.Report, error) {
	row, err := s.q.GetReport(ctx, db.Generated(s.pool), generated.GetReportParams{TenantID: tenantID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return reports.Report{}, reports.ErrNotFound
	}
	if err != nil {
		return reports.Report{}, fmt.Errorf("read report %s: %w", id, err)
	}
	invites, err := s.q.ListReportInvites(ctx, db.Generated(s.pool), generated.ListReportInvitesParams{TenantID: tenantID, ReportID: id})
	if err != nil {
		return reports.Report{}, fmt.Errorf("read the invites of report %s: %w", id, err)
	}
	return reportOf(row, invites), nil
}

// ListByAuthor returns the author's reports, most recently changed first.
// The list carries no invites; Get does.
func (s *ReportStoreSqlc) ListByAuthor(ctx context.Context, tenantID, authorID string) ([]reports.Report, error) {
	rows, err := s.q.ListReportsByAuthor(ctx, db.Generated(s.pool), generated.ListReportsByAuthorParams{TenantID: tenantID, AuthorID: authorID})
	if err != nil {
		return nil, fmt.Errorf("list the reports of %s: %w", authorID, err)
	}
	out := make([]reports.Report, 0, len(rows))
	for _, row := range rows {
		out = append(out, reportOf(row, nil))
	}
	return out, nil
}

// SetVersion moves the report from version from to version to.
func (s *ReportStoreSqlc) SetVersion(ctx context.Context, tenantID, id string, from, to int, sizeBytes int64, fileCount int) error {
	n, err := s.q.SetReportVersion(ctx, db.Generated(s.pool), generated.SetReportVersionParams{
		TenantID: tenantID, ID: id, Version: int32(from), Version_2: int32(to),
		SizeBytes: sizeBytes, FileCount: int32(fileCount),
	})
	if err != nil {
		return fmt.Errorf("move report %s to version %d: %w", id, to, err)
	}
	if n == 0 {
		if _, err := s.Get(ctx, tenantID, id); err != nil {
			return err
		}
		return reports.ErrVersionMoved
	}
	return nil
}

// Update changes the title and the visibility.
func (s *ReportStoreSqlc) Update(ctx context.Context, tenantID, id, title string, visibility reports.Visibility) error {
	n, err := s.q.UpdateReport(ctx, db.Generated(s.pool), generated.UpdateReportParams{
		TenantID: tenantID, ID: id, Title: title, Visibility: string(visibility),
	})
	if err != nil {
		return fmt.Errorf("update report %s: %w", id, err)
	}
	if n == 0 {
		return reports.ErrNotFound
	}
	return nil
}

// SetInvites replaces the invited emails in one transaction, so a reader sees
// the old list or the new one, never a mix.
func (s *ReportStoreSqlc) SetInvites(ctx context.Context, tenantID, id string, emails []string) error {
	adapter, ok := s.pool.(*db.PgxAdapter)
	if !ok || adapter.Pool == nil {
		return fmt.Errorf("report store: replacing invites needs a pgx pool to run atomically, got DBTX %T", s.pool)
	}
	tx, err := adapter.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("report store: begin the invites transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit
	q := db.Generated(&db.PgxTxAdapter{Tx: tx})

	n, err := s.q.TouchReport(ctx, q, generated.TouchReportParams{TenantID: tenantID, ID: id})
	if err != nil {
		return fmt.Errorf("lock report %s: %w", id, err)
	}
	if n == 0 {
		return reports.ErrNotFound
	}
	if err := s.q.DeleteReportInvites(ctx, q, generated.DeleteReportInvitesParams{TenantID: tenantID, ReportID: id}); err != nil {
		return fmt.Errorf("clear the invites of report %s: %w", id, err)
	}
	for _, email := range emails {
		if err := s.q.InsertReportInvite(ctx, q, generated.InsertReportInviteParams{ReportID: id, TenantID: tenantID, Email: email}); err != nil {
			return fmt.Errorf("invite %s to report %s: %w", email, id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("report store: commit the invites of report %s: %w", id, err)
	}
	return nil
}

// Delete removes the report; its invites go with it (ON DELETE CASCADE).
func (s *ReportStoreSqlc) Delete(ctx context.Context, tenantID, id string) error {
	n, err := s.q.DeleteReport(ctx, db.Generated(s.pool), generated.DeleteReportParams{TenantID: tenantID, ID: id})
	if err != nil {
		return fmt.Errorf("delete report %s: %w", id, err)
	}
	if n == 0 {
		return reports.ErrNotFound
	}
	return nil
}

// CountByTenant counts the tenant's reports, for the "reports" plan limit.
func (s *ReportStoreSqlc) CountByTenant(ctx context.Context, tenantID string) (int, error) {
	n, err := s.q.CountReportsByTenant(ctx, db.Generated(s.pool), tenantID)
	if err != nil {
		return 0, fmt.Errorf("count the reports of tenant %s: %w", tenantID, err)
	}
	return int(n), nil
}

// ReportFinderSqlc opens a report by id across tenants. It must be built over
// the cross-tenant worker pool: on the request pool it sees only the
// caller's own tenant.
type ReportFinderSqlc struct {
	pool db.DBTX
	q    *generated.Queries
}

var _ reports.Finder = (*ReportFinderSqlc)(nil)

// NewReportFinderSqlc builds the finder over the worker pool.
func NewReportFinderSqlc(workerPool db.DBTX) *ReportFinderSqlc {
	return &ReportFinderSqlc{pool: workerPool, q: generated.New()}
}

// Find reads the report and its invites.
func (f *ReportFinderSqlc) Find(ctx context.Context, id string) (reports.Report, error) {
	row, err := f.q.FindReportAcrossTenants(ctx, db.Generated(f.pool), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return reports.Report{}, reports.ErrNotFound
	}
	if err != nil {
		return reports.Report{}, fmt.Errorf("find report %s: %w", id, err)
	}
	invites, err := f.q.ListReportInvitesAcrossTenants(ctx, db.Generated(f.pool), id)
	if err != nil {
		return reports.Report{}, fmt.Errorf("read the invites of report %s: %w", id, err)
	}
	return reportOf(row, invites), nil
}

func reportOf(row generated.Report, invites []string) reports.Report {
	return reports.Report{
		ID: row.ID, TenantID: row.TenantID, AuthorID: row.AuthorID, AuthorEmail: row.AuthorEmail,
		Title: row.Title, Visibility: reports.Visibility(row.Visibility), Version: int(row.Version),
		SizeBytes: row.SizeBytes, FileCount: int(row.FileCount), Invites: invites,
		CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time,
	}
}
