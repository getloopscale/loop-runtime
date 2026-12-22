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

// The history query orders the records of a reference by the order they were
// inserted (id), not by uploaded_at, the start of each transaction. In
// production the inserts are ordered by the archive's lock: Write records the
// provenance in the transaction that took it, and keeps it to the commit
// (TestAWriteHoldsTheTenantAndArchiveLocksWhileItStores). This test proves the
// SQL side alone: A's transaction begins strictly before B's, records after it,
// and the test checks that inversion on the rows before it reads the history.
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
	var earlyStart time.Time
	if err := early.QueryRow(ctx, "SELECT now()").Scan(&earlyStart); err != nil {
		t.Fatal(err)
	}
	// B's transaction begins once the database clock has passed A's start: the
	// condition is read from the clock that sets uploaded_at, not waited for.
	for {
		var passed bool
		if err := pool.QueryRow(ctx, "SELECT clock_timestamp() > $1", earlyStart).Scan(&passed); err != nil {
			t.Fatal(err)
		}
		if passed {
			break
		}
	}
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

	var inverted bool
	if err := pool.QueryRow(ctx, `SELECT a.uploaded_at < b.uploaded_at AND a.id > b.id
		FROM source_uploads a, source_uploads b
		WHERE a.tenant_id = $1 AND a.source_ref = $2 AND a.commit_sha = $3
		  AND b.tenant_id = $1 AND b.source_ref = $2 AND b.commit_sha = $4`,
		tenant, ref, commitA, commitB).Scan(&inverted); err != nil {
		t.Fatalf("read the two records: %v", err)
	}
	if !inverted {
		t.Fatal("A's record is not both the earlier transaction and the later insert: the test did not build the case it proves")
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
