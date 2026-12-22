// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// source_archives (migration 000091) maps a tenant's source reference to the
// archive its builds download. A reference keeps its archive for good: the same
// bytes again are accepted, other bytes are refused in the one statement, and
// another tenant does not resolve it. The webhook and controller paths run this
// on the worker pool, across tenants.
func TestSourceArchivesKeepOneArchivePerReference(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tnA, tnB = "source-archives-uid", "acct-source-archives", "tn-source-archives-a", "tn-source-archives-b"
	projectCapSeed(t, seed, owner, acct, tnA, tnB, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) }) // source_archives cascades with the tenant
	ctx := context.Background()
	archives := &store.PostgresSourceArchiveStore{DB: &db.PgxAdapter{Pool: workerPool(t)}}

	ref := strings.Repeat("c", 40)
	first := sourcearchive.Record{
		Archive:   sourcearchive.Archive{Digest: strings.Repeat("a", 64), Size: 42},
		Origin:    sourcearchive.OriginGitHub,
		CommitSHA: ref,
	}
	if err := archives.Publish(ctx, tnA, ref, first, objectAlreadyStored); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := archives.Publish(ctx, tnA, ref, first, objectAlreadyStored); err != nil {
		t.Fatalf("recording the same archive again: %v", err)
	}
	got, err := archives.Lookup(ctx, tnA, ref)
	if err != nil || !sourcearchive.ValidObjectID(got.ObjectID) {
		t.Fatalf("Lookup = %+v, %v; want a resolvable reference with its object", got, err)
	}
	kept := got
	got.ObjectID = ""
	if got != first {
		t.Fatalf("Lookup = %+v; want %+v", got, first)
	}

	other := first
	other.Digest = strings.Repeat("b", 64)
	if err := archives.Publish(ctx, tnA, ref, other, objectAlreadyStored); !errors.Is(err, sourcearchive.ErrReferenceConflict) {
		t.Fatalf("recording other bytes under the same reference: err = %v, want ErrReferenceConflict", err)
	}
	if got, _ := archives.Lookup(ctx, tnA, ref); got != kept {
		t.Fatalf("a refused record changed the reference: %+v", got)
	}
	if _, err := archives.Lookup(ctx, tnB, ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("another tenant resolved the reference: err = %v, want ErrNotRecorded", err)
	}
}
