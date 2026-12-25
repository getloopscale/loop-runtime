// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

type deferral struct {
	item store.QueuedScaleSync
	next time.Time
	err  string
}

// memoryQueue is the queue's rows, with the conditions of its statements: a
// row is removed or deferred only for the request that read it.
type memoryQueue struct {
	rows     []store.QueuedScaleSync
	done     []store.QueuedScaleSync
	deferred []deferral
}

func (q *memoryQueue) Due(context.Context, int32) ([]store.QueuedScaleSync, error) {
	return append([]store.QueuedScaleSync(nil), q.rows...), nil
}

func (q *memoryQueue) Done(_ context.Context, item store.QueuedScaleSync) error {
	q.done = append(q.done, item)
	return nil
}

func (q *memoryQueue) Defer(_ context.Context, item store.QueuedScaleSync, next time.Time, lastError string) error {
	q.deferred = append(q.deferred, deferral{item: item, next: next, err: lastError})
	return nil
}

var loopNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func queuedShop(attempts int32) store.QueuedScaleSync {
	return store.QueuedScaleSync{TenantID: "tn-1", ProjectID: "shop", Environment: "production",
		RequestedAt: loopNow.Add(-time.Minute), Attempts: attempts}
}

func loopWith(queue *memoryQueue, sync *recordingSync) *ScaleSyncLoop {
	return &ScaleSyncLoop{Queue: queue, Sync: sync, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return loopNow }}
}

func TestScaleSyncLoopSyncsAQueuedEnvironmentOnceTheOperationEnds(t *testing.T) {
	// Arrange
	queue := &memoryQueue{rows: []store.QueuedScaleSync{queuedShop(2)}}
	sync := &recordingSync{}

	// Act
	err := loopWith(queue, sync).RunOnce(context.Background())

	// Assert
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if want, _ := naming.ArgoAppName("tn-1", "shop", "production"); len(sync.apps) != 1 || sync.apps[0] != want {
		t.Errorf("synced %v, want [tn-1-shop-production]", sync.apps)
	}
	if len(queue.done) != 1 || len(queue.deferred) != 0 {
		t.Errorf("done %d, deferred %d; want the row removed", len(queue.done), len(queue.deferred))
	}
}

func TestScaleSyncLoopDefersWhileTheOperationStillRuns(t *testing.T) {
	cases := []struct {
		attempts int32
		wait     time.Duration
	}{
		{0, 5 * time.Second},
		{1, 10 * time.Second},
		{3, 40 * time.Second},
		{4, time.Minute},
		{20, time.Minute},
	}
	for _, tc := range cases {
		queue := &memoryQueue{rows: []store.QueuedScaleSync{queuedShop(tc.attempts)}}
		sync := &recordingSync{err: loopruntimeerrors.ErrSyncOperationInProgress}

		if err := loopWith(queue, sync).RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}

		if len(queue.done) != 0 || len(queue.deferred) != 1 {
			t.Fatalf("attempts %d: done %d, deferred %d; want the row kept for another try",
				tc.attempts, len(queue.done), len(queue.deferred))
		}
		if got := queue.deferred[0].next.Sub(loopNow); got != tc.wait {
			t.Errorf("attempts %d: next try in %s, want %s", tc.attempts, got, tc.wait)
		}
		if queue.deferred[0].err == "" {
			t.Errorf("attempts %d: the refusal was not recorded", tc.attempts)
		}
	}
}

func TestScaleSyncLoopDropsTheScaleOfADeletedEnvironment(t *testing.T) {
	queue := &memoryQueue{rows: []store.QueuedScaleSync{queuedShop(0)}}
	sync := &recordingSync{err: deploycontracts.ErrSyncApplicationNotFound}

	if err := loopWith(queue, sync).RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	if len(queue.done) != 1 || len(queue.deferred) != 0 {
		t.Errorf("done %d, deferred %d; want the row removed: nothing is left to sync", len(queue.done), len(queue.deferred))
	}
}

type failingDue struct{ memoryQueue }

func (failingDue) Due(context.Context, int32) ([]store.QueuedScaleSync, error) {
	return nil, errors.New("database unreachable")
}

func TestScaleSyncLoopReportsAQueueItCannotRead(t *testing.T) {
	l := loopWith(&memoryQueue{}, &recordingSync{})
	l.Queue = &failingDue{}

	if err := l.RunOnce(context.Background()); err == nil {
		t.Fatal("RunOnce = nil, want the read error")
	}
}
