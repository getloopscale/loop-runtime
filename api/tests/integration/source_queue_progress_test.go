// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	loopruntimedb "github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// stuckObjects refuses, every time, to remove the first key it is asked to
// remove, as a bucket does for an object under a legal hold.
type stuckObjects struct {
	*dirObjects
	mu    sync.Mutex
	stuck string
	asks  map[string]int
}

func (s *stuckObjects) Remove(ctx context.Context, bucket, key string) error {
	s.mu.Lock()
	if s.stuck == "" {
		s.stuck = key
	}
	s.asks[key]++
	stuck := s.stuck == key
	s.mu.Unlock()
	if stuck {
		return errors.New("object is under a legal hold")
	}
	return s.dirObjects.Remove(ctx, bucket, key)
}

// A queued removal that keeps failing is retried later, with its failures
// counted, and never holds back the removals queued after it, even one at a
// time.
func TestARemovalThatKeepsFailingDoesNotHoldBackTheQueue(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tenant, other = "source-queue-uid", "acct-source-queue", "tn-source-queue-a", "tn-source-queue-b"
	forgetBuilds(t, tenant, other)
	projectCapSeed(t, seed, owner, acct, tenant, other, "starter")
	t.Cleanup(func() {
		forgetBuilds(t, tenant, other)
		projectCapCleanup(t, seed, owner)
		forgetSources(t, tenant, other)
	})
	worker := &loopruntimedb.PgxAdapter{Pool: workerPool(t)}
	sources := &store.PostgresSourceArchiveStore{DB: worker}
	objects := &stuckObjects{dirObjects: &dirObjects{root: t.TempDir()}, asks: map[string]int{}}
	ctx := context.Background()
	var keys []string
	for _, n := range []string{"1", "2"} {
		ref := strings.Repeat(n, 40)
		if err := sources.Publish(ctx, tenant, ref, sourcearchive.Record{
			Archive: sourcearchive.Archive{Digest: strings.Repeat(n, 64), Size: 10}, Origin: sourcearchive.OriginGitHub, CommitSHA: ref,
		}, func(ctx context.Context, key string) error {
			return objects.Upload(ctx, journeyBucket, key, strings.NewReader("archive"))
		}); err != nil {
			t.Fatalf("Publish %s: %v", ref, err)
		}
		keys = append(keys, storedKey(t, sources, tenant, ref))
	}
	backdate(t, tenant, 400*24*time.Hour)
	now := time.Now().Truncate(time.Microsecond) // as PostgreSQL stores it
	collector := &sourcearchive.Collector{
		Store: sources, Objects: objects, Bucket: journeyBucket, KeepUnused: 7 * 24 * time.Hour, Batch: 1,
		Now: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	removed, err := collector.RunOnce(ctx)

	healthy := keys[0]
	if healthy == objects.stuck {
		healthy = keys[1]
	}
	if removed != 1 || objects.has(journeyBucket, healthy) {
		t.Fatalf("removed %d; the removal queued after the failing one is still stored: %v", removed, objects.has(journeyBucket, healthy))
	}
	if !errors.Is(err, sourcearchive.ErrRunIncomplete) {
		t.Fatalf("RunOnce = %v, want ErrRunIncomplete for the removal it kept", err)
	}
	var attempts int
	var nextAttempt time.Time
	var lastError string
	if err := worker.Pool.QueryRow(ctx,
		`SELECT attempts, next_attempt_at, COALESCE(last_error, '') FROM source_archive_deletions WHERE tenant_id = $1`, tenant,
	).Scan(&attempts, &nextAttempt, &lastError); err != nil {
		t.Fatalf("read the kept removal: %v", err)
	}
	if attempts != 1 || !nextAttempt.After(now) || !strings.Contains(lastError, "legal hold") {
		t.Fatalf("kept removal = %d attempts, next at %v (now %v), last error %q", attempts, nextAttempt, now, lastError)
	}

	// Before its next attempt is due, a run leaves it alone; once due, it is
	// tried again and its failures add up.
	if _, err := collector.RunOnce(ctx); err != nil {
		t.Fatalf("a run before the retry is due: %v", err)
	}
	if objects.asks[objects.stuck] != 1 {
		t.Fatalf("the failing removal was tried %d times before its retry was due", objects.asks[objects.stuck])
	}
	firstWait := nextAttempt.Sub(now)
	now = nextAttempt.Add(time.Second)
	if _, err := collector.RunOnce(ctx); !errors.Is(err, sourcearchive.ErrRunIncomplete) {
		t.Fatalf("the run once the retry is due = %v, want ErrRunIncomplete", err)
	}
	var later time.Time
	if err := worker.Pool.QueryRow(ctx,
		`SELECT attempts, next_attempt_at FROM source_archive_deletions WHERE tenant_id = $1`, tenant,
	).Scan(&attempts, &later); err != nil {
		t.Fatalf("read the kept removal again: %v", err)
	}
	if attempts != 2 || later.Sub(now) != 2*firstWait {
		t.Fatalf("after a second failure: %d attempts, next in %v, want twice the first wait of %v", attempts, later.Sub(now), firstWait)
	}
}
