// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
)

// DeployEventSource is the source of the API's own deploy events in platform_events.
const DeployEventSource = "loop-runtime-api"

// ErrUnknownTenant is an event for a tenant that does not exist.
var ErrUnknownTenant = errors.New("platform event: unknown tenant")

// EventIDField is the field of every platform event's payload that holds the event's own id:
// the row's id in decimal, as a JSON string. A trigger of the platform_events table writes it
// when the event is recorded, whoever writes the row, and no writer sets it. The console delivers the
// payload as the webhook body and sends the same value as the X-LoopScale-Event-Id header, so
// a receiver counts an event once across retries and across deliveries to several webhooks.
const EventIDField = "event_id"

// PlatformEvent is one event a platform service posts for a tenant (migration 000083). The
// console delivers Payload as the webhook body, so it carries customer-safe fields only. The
// recorded payload also carries EventIDField.
type PlatformEvent struct {
	// Source is the service account that posted it.
	Source string
	// IdempotencyKey names the episode: the same source and key again is the same event.
	IdempotencyKey string
	EventType      string
	TenantID       string
	// CorrelationID is "" for none.
	CorrelationID string
	Payload       []byte
}

// PlatformEventStore appends the events services post, on the cross-tenant pool: the route
// is not scoped to one tenant, and the worker role may write the outbox for any.
type PlatformEventStore struct {
	DB db.DBTX
	q  *generated.Queries
}

// NewPlatformEventStore builds the store over the cross-tenant pool.
func NewPlatformEventStore(crossTenant db.DBTX) *PlatformEventStore {
	return &PlatformEventStore{DB: crossTenant, q: generated.New()}
}

// Append records ev and answers whether it is new. An event already recorded for the same
// source and key is not new, and not an error; a tenant that does not exist is
// ErrUnknownTenant.
func (s *PlatformEventStore) Append(ctx context.Context, ev PlatformEvent) (bool, error) {
	var corr *string
	if ev.CorrelationID != "" {
		corr = &ev.CorrelationID
	}
	_, err := s.q.InsertPlatformEvent(ctx, db.Generated(s.DB), generated.InsertPlatformEventParams{
		Source:         ev.Source,
		IdempotencyKey: ev.IdempotencyKey,
		EventType:      ev.EventType,
		TenantID:       ev.TenantID,
		CorrelationID:  corr,
		Payload:        ev.Payload,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "platform_events_tenant_id_fkey" {
		return false, fmt.Errorf("%w: %s", ErrUnknownTenant, ev.TenantID)
	}
	if err != nil {
		return false, fmt.Errorf("platform event: append %s for %s: %w", ev.EventType, ev.TenantID, err)
	}
	return true, nil
}
