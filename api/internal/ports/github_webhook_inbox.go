// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"context"
	"time"
)

// WebhookDelivery is a GitHub webhook delivery held by the inbox, as a worker claimed it.
// LeaseToken names the claim: only the holder of the current one changes the delivery.
type WebhookDelivery struct {
	ID         string
	EventType  string
	Payload    []byte
	Attempts   int
	LeaseToken string
}

// WebhookInboxCounts is what the inbox holds that is not done.
type WebhookInboxCounts struct {
	Pending       int64
	Dead          int64
	OldestPending time.Duration
}

// WebhookInbox is the durable inbox of GitHub webhook deliveries (#879): the handler
// accepts a delivery into it before answering GitHub, and a fixed pool of workers
// processes what it holds. Every method that names a claimed delivery returns false when
// the claim is no longer the current one (its lease ran out and another worker took it).
type WebhookInbox interface {
	// Accept records a delivery about subject (what it is about, such as a branch or a
	// pull request; "" when no ordering applies). False: the delivery id is already
	// recorded.
	Accept(ctx context.Context, deliveryID, eventType, subject string, payload []byte) (bool, error)
	// Supersede marks done, unprocessed, every pending delivery no worker holds that has a
	// later delivery about the same subject, and returns how many.
	Supersede(ctx context.Context) (int64, error)
	// Claim takes the oldest due delivery no worker holds, for lease, among those that are
	// the latest of their subject while no other delivery of the subject is held. Nil:
	// none is due.
	Claim(ctx context.Context, lease time.Duration) (*WebhookDelivery, error)
	// Confirm reports whether d's claim still stands before it runs: its lease is live
	// under its token, and no other delivery of its subject was recorded after it or is
	// held. Two claims of one subject can cross; the worker whose claim does not stand
	// gives its delivery back.
	Confirm(ctx context.Context, d WebhookDelivery) (bool, error)
	// Extend renews the lease of a delivery being processed.
	Extend(ctx context.Context, d WebhookDelivery, lease time.Duration) (bool, error)
	// Complete marks the delivery processed.
	Complete(ctx context.Context, d WebhookDelivery) (bool, error)
	// Retry records a failed attempt and makes the delivery due again at next. lastError
	// is stored as given; the store makes it fit.
	Retry(ctx context.Context, d WebhookDelivery, next time.Time, lastError string) (bool, error)
	// Release gives the delivery back, due now, without counting the attempt.
	Release(ctx context.Context, d WebhookDelivery) (bool, error)
	// Bury gives up on the delivery; it stays, dead, until someone looks at it.
	Bury(ctx context.Context, d WebhookDelivery, lastError string) (bool, error)
	// Counts reports the pending and dead deliveries.
	Counts(ctx context.Context) (WebhookInboxCounts, error)
}
