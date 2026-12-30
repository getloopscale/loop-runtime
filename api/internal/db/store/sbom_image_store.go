// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
)

// SBOMImage is the unit of work of the SBOM reconciler: an image, named by the tenant, the
// project row whose repositories hold it, the app (its repository) and its digest. Every
// release row of the image moves together. Attempts is the most scans any of its pending rows
// counts.
type SBOMImage struct {
	TenantID   string
	ProjectRef string // empty when the build names no project row
	AppName    string
	Digest     string
	Attempts   int
	// PendingSince is when its oldest pending row was written.
	PendingSince time.Time
	// ProjectDeleting is whether a deletion of the whole project row is under way, which
	// removes the repositories that hold the image.
	ProjectDeleting bool
}

// SBOM is where a finished SBOM is and what it holds.
type SBOM struct {
	S3Key          string
	Format         string
	ComponentCount int
}

// SBOMImageStore reads and moves the SBOM status of release rows across tenants (migration
// 000120). It runs on the worker pool.
type SBOMImageStore struct {
	q    *generated.Queries
	pool db.DBTX
}

// NewSBOMImageStore returns a store on pool, which must reach every tenant's rows
// (loop_runtime_worker).
func NewSBOMImageStore(pool db.DBTX) *SBOMImageStore {
	return &SBOMImageStore{q: generated.New(), pool: pool}
}

// PendingImages lists at most maxImages images that have a pending row, oldest first.
func (s *SBOMImageStore) PendingImages(ctx context.Context, maxImages int) ([]SBOMImage, error) {
	rows, err := s.q.ListPendingSBOMImages(ctx, db.Generated(s.pool), int32(maxImages)) //nolint:gosec // G115: a small page size
	if err != nil {
		return nil, fmt.Errorf("sbom image store: list pending images: %w", err)
	}
	images := make([]SBOMImage, 0, len(rows))
	for _, r := range rows {
		images = append(images, SBOMImage{TenantID: r.TenantID, ProjectRef: r.ProjectRef, AppName: r.AppName, Digest: r.ImageDigest, Attempts: int(r.Attempts), PendingSince: r.PendingSince.Time, ProjectDeleting: r.ProjectDeleting})
	}
	return images, nil
}

// ReadySBOM returns an SBOM a row of the image already has, and whether there is one.
func (s *SBOMImageStore) ReadySBOM(ctx context.Context, img SBOMImage) (SBOM, bool, error) {
	row, err := s.q.ReadySBOMOfImage(ctx, db.Generated(s.pool), generated.ReadySBOMOfImageParams{
		TenantID: img.TenantID, ProjectRef: img.ProjectRef, AppName: img.AppName, ImageDigest: img.Digest,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SBOM{}, false, nil
	}
	if err != nil {
		return SBOM{}, false, fmt.Errorf("sbom image store: read the SBOM of %s: %w", img.Digest, err)
	}
	return SBOM{S3Key: row.SbomS3Key, Format: row.SbomFormat, ComponentCount: int(row.SbomComponentCount)}, true, nil
}

// MarkReady gives every pending row of the image its SBOM and returns how many rows moved.
func (s *SBOMImageStore) MarkReady(ctx context.Context, img SBOMImage, sbom SBOM) (int64, error) {
	n, err := s.q.MarkImageSBOMReady(ctx, db.Generated(s.pool), generated.MarkImageSBOMReadyParams{
		SbomS3Key: sbom.S3Key, SbomFormat: sbom.Format, SbomComponentCount: int32(sbom.ComponentCount), //nolint:gosec // G115: a component count
		TenantID: img.TenantID, ProjectRef: img.ProjectRef, AppName: img.AppName, ImageDigest: img.Digest,
	})
	if err != nil {
		return 0, fmt.Errorf("sbom image store: mark the SBOM of %s ready: %w", img.Digest, err)
	}
	return n, nil
}

// MarkFailed fails every pending row of the image with reason and returns how many moved.
func (s *SBOMImageStore) MarkFailed(ctx context.Context, img SBOMImage, reason string) (int64, error) {
	if reason == "" {
		return 0, errors.New("sbom image store: a failed SBOM needs a reason")
	}
	n, err := s.q.MarkImageSBOMFailed(ctx, db.Generated(s.pool), generated.MarkImageSBOMFailedParams{
		SbomFailure: reason, TenantID: img.TenantID, ProjectRef: img.ProjectRef, AppName: img.AppName, ImageDigest: img.Digest,
	})
	if err != nil {
		return 0, fmt.Errorf("sbom image store: mark the SBOM of %s failed: %w", img.Digest, err)
	}
	return n, nil
}

// CountAttempt moves the image's pending rows from attempt seen to seen+1 and says whether
// this call did: false when another reconciler already counted that attempt, or no row of
// the image is pending any more.
func (s *SBOMImageStore) CountAttempt(ctx context.Context, img SBOMImage, seen int) (bool, error) {
	n, err := s.q.CountImageSBOMAttempt(ctx, db.Generated(s.pool), generated.CountImageSBOMAttemptParams{
		Seen: int32(seen), TenantID: img.TenantID, ProjectRef: img.ProjectRef, AppName: img.AppName, ImageDigest: img.Digest, //nolint:gosec // G115: a small attempt count
	})
	if err != nil {
		return false, fmt.Errorf("sbom image store: count attempt %d of %s: %w", seen, img.Digest, err)
	}
	return n > 0, nil
}
