// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
)

// The scale of an environment registered for delivery (slice 3 of the operator plan). It is a
// change of configuration through the outbox (OperatorConfiguration): the decision worker
// renders its revision when it starts (OperatorRender), and the cell applies it as any
// revision. The saved scaling configuration is written in the same transaction, so a later
// deploy or rollback renders the same scale; nothing is pushed to GitOps.

// ScalingConfigWriter saves an app's scaling configuration in a transaction
// (store.PostgresScalingStore).
type ScalingConfigWriter interface {
	Upsert(ctx context.Context, tx db.DBTX, incoming *store.ScalingConfig) (*store.ScalingConfig, bool, error)
}

// OperatorScale asks for the scales of environments registered for delivery.
type OperatorScale struct {
	Configuration *OperatorConfiguration
	Configs       ScalingConfigWriter
}

// errOperatorScaleNotWired refuses a scale when the composition root wired no request or no
// store of scaling configurations.
var errOperatorScaleNotWired = errors.New("operator scale: no configuration request or scaling store wired")

// RequestScale saves req.Config and asks for its change of scale, in one transaction. An
// environment that is not registered for delivery is scaling.ErrNotRegisteredForDelivery:
// the caller scales it through GitOps. A replay of the same Idempotency-Key answers its
// operation and saves nothing, so a later scale stays saved.
func (s *OperatorScale) RequestScale(ctx context.Context, req scaling.OperatorScaleRequest) (scaling.OperatorScaleAnswer, error) {
	if s.Configuration == nil || s.Configs == nil {
		return scaling.OperatorScaleAnswer{}, errOperatorScaleNotWired
	}
	c := req.Config
	configuration, err := ports.CanonicalScaleConfiguration(scaling.ScaleConfigurationOf(c))
	if err != nil {
		return scaling.OperatorScaleAnswer{}, fmt.Errorf("operator scale: app %s of %s/%s: %w", c.AppName, c.ProjectID, c.Environment, err)
	}
	var changed bool
	answer, err := s.Configuration.Request(ctx, ConfigurationRequest{
		TenantID: c.TenantID, ProjectID: c.ProjectID, Environment: c.Environment,
		Kind: ports.DeliveryOperationScale, Configuration: configuration,
		IdempotencyKey: req.IdempotencyKey, CorrelationID: req.CorrelationID,
		InTransaction: func(ctx context.Context, tx *db.PgxTxAdapter, _ ports.DeliveryEnvironment) error {
			row := c
			_, ch, err := s.Configs.Upsert(ctx, tx, &row)
			if err != nil {
				return fmt.Errorf("operator scale: save the scale of app %s: %w", c.AppName, err)
			}
			changed = ch
			return nil
		},
	})
	if errors.Is(err, ErrConfigurationNotRegistered) {
		return scaling.OperatorScaleAnswer{}, fmt.Errorf("%w: %w", scaling.ErrNotRegisteredForDelivery, err)
	}
	if err != nil {
		return scaling.OperatorScaleAnswer{}, err
	}
	return scaling.OperatorScaleAnswer{OperationID: answer.OperationID, Changed: changed}, nil
}
