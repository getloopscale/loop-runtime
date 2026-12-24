// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domainsadapter

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DomainWorkChannel is the Postgres channel a commit notifies when it moves a domain into
// verified or removing (migration 000101, trigger custom_domains_notify_work). The payload
// is the domain.
const DomainWorkChannel = "loop_runtime_domain_work"

// maxListenBackoff caps the wait between two attempts to listen again. A connection that
// listened at least that long resets the wait: one that drops at once, over and over, must
// not ask for a scan every second.
const maxListenBackoff = 30 * time.Second

// notificationConn is a connection that LISTENs on DomainWorkChannel.
type notificationConn interface {
	WaitForNotification(ctx context.Context) (*pgconn.Notification, error)
	Close(ctx context.Context) error
}

// WorkListener calls OnWork for each notification on DomainWorkChannel, so the domain
// provisioner scans as soon as the API marks a domain, from whichever process the API runs
// in (#1352). It also calls OnWork each time it starts listening, because a notification
// sent while it was not listening is lost. When the connection drops it listens again,
// waiting longer each time up to maxListenBackoff; meanwhile the provisioner still scans
// on its interval, so a lost connection costs time, not domains.
type WorkListener struct {
	connect func(ctx context.Context) (notificationConn, error)
	onWork  func()
	logger  *slog.Logger
}

// NewWorkListener listens on a connection of pool, taken out of the pool for as long as
// it listens: a LISTEN stays on its connection, and a pooled connection would carry it to
// other queries.
func NewWorkListener(pool *pgxpool.Pool, onWork func(), logger *slog.Logger) *WorkListener {
	return &WorkListener{connect: listenOn(pool), onWork: onWork, logger: logger}
}

func listenOn(pool *pgxpool.Pool) func(ctx context.Context) (notificationConn, error) {
	return func(ctx context.Context) (notificationConn, error) {
		pooled, err := pool.Acquire(ctx)
		if err != nil {
			return nil, fmt.Errorf("acquire a connection: %w", err)
		}
		conn := pooled.Hijack()
		if _, err := conn.Exec(ctx, "LISTEN "+DomainWorkChannel); err != nil {
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = conn.Close(closeCtx) // the LISTEN error is the one worth returning
			return nil, fmt.Errorf("listen on %s: %w", DomainWorkChannel, err)
		}
		return conn, nil
	}
}

// Start listens until ctx is cancelled.
func (l *WorkListener) Start(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		listenedFor, err := l.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		if listenedFor >= maxListenBackoff {
			backoff = time.Second
		}
		l.logger.Warn("domain work listener: not listening, the provisioner scans on its interval until it listens again",
			"channel", DomainWorkChannel, "error", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, maxListenBackoff)
	}
}

// listen connects, calls OnWork once, then once per notification, until the connection
// fails. listenedFor is how long it listened, zero when it never got as far.
func (l *WorkListener) listen(ctx context.Context) (listenedFor time.Duration, err error) {
	conn, err := l.connect(ctx)
	if err != nil {
		return 0, err
	}
	since := time.Now()
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if closeErr := conn.Close(closeCtx); closeErr != nil {
			l.logger.Warn("domain work listener: closing the connection failed", "error", closeErr)
		}
	}()
	l.logger.Info("domain work listener: listening", "channel", DomainWorkChannel)
	l.onWork()
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return time.Since(since), fmt.Errorf("wait for a notification on %s: %w", DomainWorkChannel, err)
		}
		l.onWork()
	}
}
