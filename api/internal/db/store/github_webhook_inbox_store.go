// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbconv"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresWebhookInbox is the durable inbox of GitHub webhook deliveries
// (github_webhook_deliveries, migration 000103, #879). The table is admin scoped, so it
// runs on the API's pool with no tenant context.
type PostgresWebhookInbox struct {
	DB db.DBTX
}

var _ ports.WebhookInbox = (*PostgresWebhookInbox)(nil)

// Accept records a delivery; false when its id is already recorded.
func (s *PostgresWebhookInbox) Accept(ctx context.Context, deliveryID, eventType, subject string, payload []byte) (bool, error) {
	var subjectArg *string
	if subject != "" {
		subjectArg = &subject
	}
	n, err := generated.New().AcceptWebhookDelivery(ctx, db.Generated(s.DB), generated.AcceptWebhookDeliveryParams{
		DeliveryID: deliveryID, EventType: eventType, Payload: payload, Subject: subjectArg,
	})
	if err != nil {
		return false, fmt.Errorf("webhook inbox: accept delivery %s: %w", deliveryID, err)
	}
	return n == 1, nil
}

// Supersede marks superseded the pending deliveries a later one of their subject replaces.
func (s *PostgresWebhookInbox) Supersede(ctx context.Context) (int64, error) {
	n, err := generated.New().SupersedeWebhookDeliveries(ctx, db.Generated(s.DB))
	if err != nil {
		return 0, fmt.Errorf("webhook inbox: supersede deliveries: %w", err)
	}
	return n, nil
}

// Claim takes the oldest due delivery no worker holds, under a new lease token.
func (s *PostgresWebhookInbox) Claim(ctx context.Context, lease time.Duration) (*ports.WebhookDelivery, error) {
	token := uuid.New()
	rows, err := generated.New().ClaimWebhookDelivery(ctx, db.Generated(s.DB), generated.ClaimWebhookDeliveryParams{
		LeaseSeconds: lease.Seconds(), LeaseToken: pgtype.UUID{Bytes: token, Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("webhook inbox: claim a due delivery: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	r := rows[0]
	return &ports.WebhookDelivery{
		ID: r.DeliveryID, EventType: r.EventType, Payload: r.Payload, Attempts: int(r.Attempts), LeaseToken: token.String(),
	}, nil
}

// Confirm reports whether d's claim still stands (ports.WebhookInbox.Confirm).
func (s *PostgresWebhookInbox) Confirm(ctx context.Context, d ports.WebhookDelivery) (bool, error) {
	token, err := leaseToken(d)
	if err != nil {
		return false, err
	}
	confirmed, err := generated.New().ConfirmWebhookDeliveryClaim(ctx, db.Generated(s.DB), generated.ConfirmWebhookDeliveryClaimParams{
		DeliveryID: d.ID, LeaseToken: token,
	})
	if err != nil {
		return false, fmt.Errorf("webhook inbox: confirm the claim of %s: %w", d.ID, err)
	}
	return confirmed, nil
}

// Extend renews the lease of a delivery being processed.
func (s *PostgresWebhookInbox) Extend(ctx context.Context, d ports.WebhookDelivery, lease time.Duration) (bool, error) {
	token, err := leaseToken(d)
	if err != nil {
		return false, err
	}
	n, err := generated.New().ExtendWebhookDeliveryLease(ctx, db.Generated(s.DB), generated.ExtendWebhookDeliveryLeaseParams{
		LeaseSeconds: lease.Seconds(), DeliveryID: d.ID, LeaseToken: token,
	})
	if err != nil {
		return false, fmt.Errorf("webhook inbox: extend the lease of %s: %w", d.ID, err)
	}
	return n == 1, nil
}

// Complete marks the delivery processed and drops its payload.
func (s *PostgresWebhookInbox) Complete(ctx context.Context, d ports.WebhookDelivery) (bool, error) {
	token, err := leaseToken(d)
	if err != nil {
		return false, err
	}
	n, err := generated.New().CompleteWebhookDelivery(ctx, db.Generated(s.DB), generated.CompleteWebhookDeliveryParams{
		DeliveryID: d.ID, LeaseToken: token,
	})
	if err != nil {
		return false, fmt.Errorf("webhook inbox: complete %s: %w", d.ID, err)
	}
	return n == 1, nil
}

// Retry records the failed attempt and makes the delivery due at next.
func (s *PostgresWebhookInbox) Retry(ctx context.Context, d ports.WebhookDelivery, next time.Time, lastError string) (bool, error) {
	token, err := leaseToken(d)
	if err != nil {
		return false, err
	}
	n, err := generated.New().RetryWebhookDelivery(ctx, db.Generated(s.DB), generated.RetryWebhookDeliveryParams{
		NextAttemptAt: dbconv.TimeToTimestamptz(next), LastError: storableError(lastError), DeliveryID: d.ID, LeaseToken: token,
	})
	if err != nil {
		return false, fmt.Errorf("webhook inbox: retry %s: %w", d.ID, err)
	}
	return n == 1, nil
}

// Release gives the delivery back, due now, without counting the attempt.
func (s *PostgresWebhookInbox) Release(ctx context.Context, d ports.WebhookDelivery) (bool, error) {
	token, err := leaseToken(d)
	if err != nil {
		return false, err
	}
	n, err := generated.New().ReleaseWebhookDelivery(ctx, db.Generated(s.DB), generated.ReleaseWebhookDeliveryParams{
		DeliveryID: d.ID, LeaseToken: token,
	})
	if err != nil {
		return false, fmt.Errorf("webhook inbox: release %s: %w", d.ID, err)
	}
	return n == 1, nil
}

// Bury marks the delivery dead, keeping its payload and error.
func (s *PostgresWebhookInbox) Bury(ctx context.Context, d ports.WebhookDelivery, lastError string) (bool, error) {
	token, err := leaseToken(d)
	if err != nil {
		return false, err
	}
	n, err := generated.New().BuryWebhookDelivery(ctx, db.Generated(s.DB), generated.BuryWebhookDeliveryParams{
		LastError: storableError(lastError), DeliveryID: d.ID, LeaseToken: token,
	})
	if err != nil {
		return false, fmt.Errorf("webhook inbox: bury %s: %w", d.ID, err)
	}
	return n == 1, nil
}

// Counts reports the pending and dead deliveries and the age of the oldest pending one.
func (s *PostgresWebhookInbox) Counts(ctx context.Context) (ports.WebhookInboxCounts, error) {
	row, err := generated.New().CountWebhookInbox(ctx, db.Generated(s.DB))
	if err != nil {
		return ports.WebhookInboxCounts{}, fmt.Errorf("webhook inbox: count: %w", err)
	}
	return ports.WebhookInboxCounts{
		Pending: row.Pending, Dead: row.Dead,
		OldestPending: time.Duration(row.OldestPendingAgeSeconds * float64(time.Second)),
	}, nil
}

func leaseToken(d ports.WebhookDelivery) (pgtype.UUID, error) {
	var u pgtype.UUID
	if err := u.Scan(d.LeaseToken); err != nil {
		return u, fmt.Errorf("webhook inbox: lease token %q of %s is not a UUID: %w", d.LeaseToken, d.ID, err)
	}
	return u, nil
}

// maxStoredErrorBytes bounds last_error (github_webhook_deliveries_last_error_size_check).
const maxStoredErrorBytes = 4096

// storableError makes an error text fit a TEXT column: PostgreSQL refuses a zero byte and
// invalid UTF-8, and an error that quotes a response body can carry both. A text the
// column refused would leave the delivery held until its lease ends, attempt after
// attempt, and never buried.
func storableError(text string) string {
	text = strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", "\uFFFD"), "\uFFFD")
	if len(text) <= maxStoredErrorBytes {
		return text
	}
	cut := maxStoredErrorBytes - len("…")
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
