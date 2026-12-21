// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// Real-Postgres tests for source_archives (migration 000091), run with
// DATABASE_URL pointing at a migrated PostgreSQL as the other _pg_ tests are:
// the refusal of a reference recorded with other bytes lives in one statement.

func TestSourceArchiveStore_PG_ResolvesARecordedReferenceAndRefusesOtherBytes(t *testing.T) {
	pool := deployEventPool(t)
	ctx := context.Background()
	seedDeployEventTenant(t, ctx, pool, "tn-src-a")
	seedDeployEventTenant(t, ctx, pool, "tn-src-b")
	s := &PostgresSourceArchiveStore{DB: &db.PgxAdapter{Pool: pool}}

	first := sourcearchive.Record{
		Archive:   sourcearchive.Archive{Digest: strings.Repeat("a", 64), Size: 42},
		Origin:    sourcearchive.OriginGitHub,
		CommitSHA: strings.Repeat("c", 40),
	}
	ref := strings.Repeat("c", 40)
	if err := s.Record(ctx, "tn-src-a", ref, first); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := s.Record(ctx, "tn-src-a", ref, first); err != nil {
		t.Fatalf("recording the same archive again: %v", err)
	}

	got, err := s.Lookup(ctx, "tn-src-a", ref)
	if err != nil || got != first {
		t.Fatalf("Lookup = %+v, %v; want %+v", got, err, first)
	}

	other := first
	other.Digest = strings.Repeat("b", 64)
	if err := s.Record(ctx, "tn-src-a", ref, other); !errors.Is(err, sourcearchive.ErrReferenceConflict) {
		t.Fatalf("recording other bytes under the same reference: err = %v, want ErrReferenceConflict", err)
	}
	if got, _ := s.Lookup(ctx, "tn-src-a", ref); got != first {
		t.Fatalf("a refused record changed the reference: %+v", got)
	}

	if _, err := s.Lookup(ctx, "tn-src-b", ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("another tenant resolved the reference: err = %v, want ErrNotRecorded", err)
	}
}
