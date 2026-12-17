// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// DeployEventSource is the source of the API's own deploy events in platform_events.
const DeployEventSource = ""

// ErrUnknownTenant is an event for a tenant that does not exist.
var ErrUnknownTenant = errors.New("platform event: unknown tenant")

// PlatformEvent is one row of the platform outbox.
type PlatformEvent struct {
	Source         string
	IdempotencyKey string
	EventType      string
	TenantID       string
	CorrelationID  string
	Payload        json.RawMessage
}

// PlatformEventStore appends events across tenants.
type PlatformEventStore struct{ DB db.DBTX }

// NewPlatformEventStore builds the store over the cross-tenant pool.
func NewPlatformEventStore(crossTenant db.DBTX) *PlatformEventStore {
	return &PlatformEventStore{DB: crossTenant}
}

// Append is not implemented yet.
func (s *PlatformEventStore) Append(context.Context, PlatformEvent) (bool, error) {
	return false, errors.New("not implemented")
}
