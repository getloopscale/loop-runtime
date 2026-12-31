// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"errors"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// OperatorScaleRequest asks for the scale of an environment registered for delivery: Config
// is saved, and its change of scale is asked for through the outbox, in one transaction
// (release.OperatorScale).
type OperatorScaleRequest struct {
	Config store.ScalingConfig
	// IdempotencyKey names the request: the same key asks for the same operation. Empty
	// asks for a new one.
	IdempotencyKey string
	CorrelationID  string
}

// OperatorScaleAnswer is where the scale stands once its operation was asked for.
type OperatorScaleAnswer struct {
	OperationID string
	// Changed is whether the saved config changed.
	Changed bool
}

// ErrNotRegisteredForDelivery is returned by a scale through the outbox of an environment that
// is not registered for delivery: the caller scales it through GitOps.
var ErrNotRegisteredForDelivery = errors.New("scaling: the environment is not registered for delivery")
