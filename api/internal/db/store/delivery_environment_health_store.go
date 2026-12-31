// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// EnvironmentsHealth reads, on the request pool under the tenant's scope, every live
// environment of the tenant registered for delivery in one query: its pause, read from its
// pause and resume operations as PauseState reads it, and the components of the last status
// its cell reported for its ACTIVE revision.
func (o *PostgresDeliveryOutbox) EnvironmentsHealth(ctx context.Context, tenantID string) ([]ports.DeliveryEnvironmentHealth, error) {
	if o.DB == nil {
		return nil, errors.New("delivery outbox: read the environments' health: no database")
	}
	if tenantID == "" {
		return nil, fmt.Errorf("delivery outbox: read the environments' health: the tenant is empty: %w", ports.ErrDeliveryInvalidRequest)
	}
	rows, err := generated.New().DeliveryEnvironmentsHealthOfTenant(ctx, db.Generated(o.DB), tenantID)
	if err != nil {
		return nil, fmt.Errorf("delivery outbox: read the environments' health of tenant %s: %w", tenantID, err)
	}
	out := make([]ports.DeliveryEnvironmentHealth, 0, len(rows))
	for _, r := range rows {
		components, err := componentsOf(r.ActiveComponents)
		if err != nil {
			return nil, fmt.Errorf("delivery outbox: the health of %s/%s: %w", r.ProjectID, r.Environment, err)
		}
		out = append(out, ports.DeliveryEnvironmentHealth{
			ProjectID: r.ProjectID, Environment: r.Environment,
			Pause:              ports.DeliveryPauseState{Requested: r.Requested, Effective: r.Effective},
			Components:         components,
			ComponentsReported: r.ActiveComponents != nil,
		})
	}
	return out, nil
}
