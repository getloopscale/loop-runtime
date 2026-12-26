// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"context"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// retiredCall is a confirmation of a cell's retirement the outbox was asked to take.
type retiredCall struct{ claim ports.DeliveryClaim }

func (o *recordingOutbox) ConfirmRetirement(_ context.Context, claim ports.DeliveryClaim) error {
	return o.record(retiredCall{claim})
}
