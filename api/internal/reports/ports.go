// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package reports

import (
	"context"
	"errors"
	"io"
)

// ErrNotFound is returned by a Store or Finder when no report has the id, or
// none the caller's tenant can see.
var ErrNotFound = errors.New("report not found")

// ErrVersionMoved is returned by Store.SetVersion when another publish moved
// the report past the version the caller started from.
var ErrVersionMoved = errors.New("report version changed during the publish")

// Store keeps reports within the caller's tenant: every method runs on the
// request pool, scoped by the tenant in ctx.
type Store interface {
	Create(ctx context.Context, r Report) error
	Get(ctx context.Context, tenantID, id string) (Report, error)
	ListByAuthor(ctx context.Context, tenantID, authorID string) ([]Report, error)
	// SetVersion moves the report from version from to version to, with the
	// size of the new version. ErrVersionMoved when it is no longer at from.
	SetVersion(ctx context.Context, tenantID, id string, from, to int, sizeBytes int64, fileCount int) error
	Update(ctx context.Context, tenantID, id, title string, visibility Visibility) error
	SetInvites(ctx context.Context, tenantID, id string, emails []string) error
	Delete(ctx context.Context, tenantID, id string) error
	// CountByTenant is the tenant's usage of the "reports" plan metric.
	CountByTenant(ctx context.Context, tenantID string) (int, error)
}

// Finder reads one report by id across tenants, with its invites, so a
// report can be opened by someone outside the tenant that published it. It
// runs on the cross-tenant pool.
type Finder interface {
	Find(ctx context.Context, id string) (Report, error)
}

// Blobs stores report files in object storage.
type Blobs interface {
	Upload(ctx context.Context, bucket, key string, data io.Reader) error
	Open(ctx context.Context, bucket, key string) (io.ReadCloser, error)
	DeletePrefix(ctx context.Context, bucket, prefix string) error
}
