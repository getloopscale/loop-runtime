// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifacts

import (
	"context"
	"errors"
	"io"
)

// ErrNotFound is returned by a Store or Finder when no artifact has the id, or
// none the caller's tenant can see.
var ErrNotFound = errors.New("artifact not found")

// ErrVersionMoved is returned by Store.SetVersion when another publish moved
// the artifact past the version the caller started from.
var ErrVersionMoved = errors.New("artifact version changed during the publish")

// Store keeps artifacts within the caller's tenant: every method runs on the
// request pool, scoped by the tenant in ctx.
type Store interface {
	Create(ctx context.Context, r Artifact) error
	Get(ctx context.Context, tenantID, id string) (Artifact, error)
	ListByAuthor(ctx context.Context, tenantID, authorID string) ([]Artifact, error)
	// SetVersion moves the artifact from version from to version to, with the
	// size of the new version. ErrVersionMoved when it is no longer at from.
	SetVersion(ctx context.Context, tenantID, id string, from, to int, sizeBytes int64, fileCount int) error
	Update(ctx context.Context, tenantID, id, title string, visibility Visibility) error
	SetInvites(ctx context.Context, tenantID, id string, emails []string) error
	Delete(ctx context.Context, tenantID, id string) error
	// CountByTenant is the tenant's usage of the "artifacts" plan metric.
	CountByTenant(ctx context.Context, tenantID string) (int, error)
}

// Finder reads one artifact by id across tenants, with its invites, so a
// artifact can be opened by someone outside the tenant that published it. It
// runs on the cross-tenant pool.
type Finder interface {
	Find(ctx context.Context, id string) (Artifact, error)
}

// Blobs stores artifact files in object storage.
type Blobs interface {
	Upload(ctx context.Context, bucket, key string, data io.Reader) error
	Open(ctx context.Context, bucket, key string) (io.ReadCloser, error)
	DeletePrefix(ctx context.Context, bucket, prefix string) error
}
