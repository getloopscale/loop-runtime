// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive

import (
	"context"
	"errors"
)

// Origin is how an archive reached the platform.
type Origin string

// The origins a recorded archive can have.
const (
	OriginUpload Origin = "upload"
	OriginGitHub Origin = "github"
)

// Errors of a Registry.
var (
	// ErrNotRecorded is a source reference with no archive: nothing to build from.
	ErrNotRecorded = errors.New("no source archive is recorded for this reference")
	// ErrReferenceConflict is a reference already recorded with other bytes.
	ErrReferenceConflict = errors.New("the source reference is already recorded with a different archive")
)

// Record is what the platform keeps about one source reference of a tenant.
type Record struct {
	Archive
	Origin Origin
	// CommitSHA is provenance only: the commit the archive was taken from, when
	// there is one. The build never reads it. For a GitHub archive it is the
	// reference itself; for an upload it belongs to that one upload (two uploads
	// of one tree from two commits share a reference) and is kept per upload.
	CommitSHA string
	// TreeModified says the upload's work tree had changes its commit does not
	// hold, so the archive is not that commit's tree. Uploads only.
	TreeModified bool
}

// Registry maps a tenant's source references to their archives. A build is
// submitted with a reference (the commit of a push or preview, the id an upload
// answered with) and resolves it here to the digest and size it will verify.
type Registry interface {
	// Publish makes ref resolve to the archive of rec, whose object store
	// writes. The reference is recorded first as not resolvable, which keeps
	// the collector away from the object, then store runs, and only after it
	// succeeds does the reference resolve and an upload's provenance get kept.
	// A failed or interrupted store leaves nothing a build can name; publishing
	// again finishes it. Publishing an archive whose removal is queued cancels
	// the removal. Recording a different archive for a recorded reference
	// returns ErrReferenceConflict and does not run store.
	Publish(ctx context.Context, tenantID, ref string, rec Record, store func(context.Context) error) error
	// Lookup returns the archive of a resolvable reference and marks it used,
	// or ErrNotRecorded. It waits for a collector working on the same archive.
	Lookup(ctx context.Context, tenantID, ref string) (Record, error)
}

// UploadRef is the reference an upload answers with: the digest of its archive,
// under the prefix the CLI and the console already show for an upload.
func UploadRef(digest string) string { return "ch-" + digest }
