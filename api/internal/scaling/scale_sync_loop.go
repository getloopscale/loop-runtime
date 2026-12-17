// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// QueuedSyncs is the queue as ScaleSyncLoop reads it, across tenants.
type QueuedSyncs interface {
	Due(ctx context.Context, limit int32) ([]store.QueuedScaleSync, error)
	Done(ctx context.Context, item store.QueuedScaleSync) error
	Defer(ctx context.Context, item store.QueuedScaleSync, next time.Time, lastError string) error
}

// Bounds of the loop. A queued sync is tried again 5 seconds after a refusal,
// doubling to at most a minute, and never dropped while its environment exists:
// the manifests are pushed, and nothing else would sync them.
const (
	scaleSyncInterval   = 5 * time.Second
	scaleSyncBatch      = 50
	scaleSyncMinBackoff = 5 * time.Second
	scaleSyncMaxBackoff = time.Minute
)

// ScaleSyncLoop syncs the environments ReleaseScaler queued while another
// ArgoCD operation of their Application ran (#686).
type ScaleSyncLoop struct {
	Queue  QueuedSyncs
	Sync   SyncTrigger
	Logger *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Start runs the loop until ctx ends.
func (l *ScaleSyncLoop) Start(ctx context.Context) {
	ticker := time.NewTicker(scaleSyncInterval)
	defer ticker.Stop()
	for {
		if err := l.RunOnce(ctx); err != nil && ctx.Err() == nil {
			l.Logger.Error("scale sync: read the queue", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RunOnce tries every due sync once. It returns an error only when the queue
// cannot be read; a sync that fails is deferred and logged.
func (l *ScaleSyncLoop) RunOnce(ctx context.Context) error {
	due, err := l.Queue.Due(ctx, scaleSyncBatch)
	if err != nil {
		return err
	}
	for _, item := range due {
		l.syncOne(ctx, item)
	}
	return nil
}

func (l *ScaleSyncLoop) syncOne(ctx context.Context, item store.QueuedScaleSync) {
	log := l.Logger.With("tenant_id", item.TenantID, "project", item.ProjectID,
		"environment", item.Environment, "attempts", item.Attempts)
	appName, err := naming.ArgoAppName(item.TenantID, item.ProjectID, item.Environment)
	if err == nil {
		err = l.Sync.TriggerSync(ctx, appName)
	}
	switch {
	case err == nil:
		log.Info("scale sync: queued scale synced", "waited", l.now().Sub(item.RequestedAt).Round(time.Second))
		l.done(ctx, log, item)
	case errors.Is(err, deploycontracts.ErrSyncApplicationNotFound):
		// The environment was deleted while its scale waited.
		log.Warn("scale sync: application gone, dropping the queued scale", "error", err)
		l.done(ctx, log, item)
	default:
		next := l.now().Add(scaleSyncBackoff(item.Attempts))
		log.Warn("scale sync: sync refused, trying again", "error", err, "next_attempt_at", next)
		if derr := l.Queue.Defer(ctx, item, next, err.Error()); derr != nil {
			log.Error("scale sync: defer", "error", derr)
		}
	}
}

func (l *ScaleSyncLoop) done(ctx context.Context, log *slog.Logger, item store.QueuedScaleSync) {
	if err := l.Queue.Done(ctx, item); err != nil {
		log.Error("scale sync: remove from the queue", "error", err)
	}
}

func (l *ScaleSyncLoop) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// scaleSyncBackoff is the wait after the attempts-th refusal.
func scaleSyncBackoff(attempts int32) time.Duration {
	backoff := scaleSyncMinBackoff
	for i := int32(0); i < attempts && backoff < scaleSyncMaxBackoff; i++ {
		backoff *= 2
	}
	return min(backoff, scaleSyncMaxBackoff)
}
