// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// Two uploads of one reference record their provenance under the archive's
// lock, in the order they take it, which need not be the order their
// transactions began: uploaded_at is the start of the transaction. Here A
// begins first and records last. The history is in the order of the records:
// A is the latest, and recording A again adds nothing.
func TestTheUploadHistoryFollowsTheOrderOfTheRecordsNotOfTheTransactions(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tenant, other = "source-provenance-order-uid", "acct-source-provenance-order", "tn-source-provenance-order-a", "tn-source-provenance-order-b"
	projectCapSeed(t, seed, owner, acct, tenant, other, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })
	ctx := context.Background()
	pool := workerPool(t)
	archives := &store.PostgresSourceArchiveStore{DB: &db.PgxAdapter{Pool: pool}}

	digest := strings.Repeat("e", 64)
	ref := sourcearchive.UploadRef(digest)
	commitX, commitA, commitB := strings.Repeat("1", 40), strings.Repeat("a", 40), strings.Repeat("b", 40)
	first := sourcearchive.Record{Archive: sourcearchive.Archive{Digest: digest, Size: 42}, Origin: sourcearchive.OriginUpload, CommitSHA: commitX}
	if err := archives.Publish(ctx, tenant, ref, first, objectAlreadyStored); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	record := func(tx generated.DBTX, commit string) {
		t.Helper()
		if err := generated.New().RecordSourceUpload(ctx, tx, generated.RecordSourceUploadParams{
			TenantID: tenant, SourceRef: ref, CommitSha: commit,
		}); err != nil {
			t.Fatalf("record %s: %v", commit, err)
		}
	}
	early, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = early.Rollback(ctx) }()
	if _, err := early.Exec(ctx, "SELECT now()"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // two distinct transaction start times
	late, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	record(late, commitB)
	if err := late.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	record(early, commitA)
	if err := early.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	history := func() []string {
		t.Helper()
		got, err := archives.Uploads(ctx, tenant, ref)
		if err != nil {
			t.Fatal(err)
		}
		commits := make([]string, 0, len(got))
		for _, r := range got {
			commits = append(commits, r.CommitSHA[:1])
		}
		return commits
	}
	if got := strings.Join(history(), ""); got != "ab1" {
		t.Fatalf("history newest first = %q, want a, b, then 1: the last record is the latest", got)
	}
	again, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	record(again, commitA)
	if err := again.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(history(), ""); got != "ab1" {
		t.Fatalf("recording the latest provenance again changed the history to %q", got)
	}
}
