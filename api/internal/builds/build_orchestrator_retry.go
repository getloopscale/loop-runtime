// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// RetryReleaseActivation retries Phase 2 (release activation) for a build stuck
// in RELEASING state. Called by the reconcile loop when it detects a RELEASING
// build whose Phase 2 was interrupted (pod crash, rollout, Gitea/ArgoCD failure).
//
// MEET-2026-03-26-008: This method does NOT check IsBuildTerminal because
// RELEASING is explicitly non-terminal. It directly runs activateRelease and
// transitions to SUCCEEDED on success or leaves in RELEASING for retry.
func (o *BuildOrchestrator) RetryReleaseActivation(ctx context.Context, build *db.Build, result deploycontracts.BuildCallbackRequest) error {
	if build.Status != string(statemachine.BPhReleasing) {
		return fmt.Errorf("retry release activation: build %s is in %s state, expected RELEASING", build.ID, build.Status)
	}

	// Phase 4A: Track retry amplification for release activation retries.
	metrics.RetryAmplificationTotal.WithLabelValues("release_activation").Inc()

	activationErr := o.activate(ctx, build, result)
	if activationErr != nil && o.deliveredDespiteConflict(ctx, build, activationErr) {
		activationErr = nil
	}
	if activationErr != nil {
		if o.failOnFinalActivationError(ctx, build, activationErr) {
			return activationErr
		}
		slog.Warn("retry release activation: Phase 2 failed, will retry on next tick",
			"build_id", build.ID, "error", activationErr)
		// The delivery activator ends the deploy itself when it can say why; a second
		// event would replace its cause with a generic one.
		if !errors.Is(activationErr, deploycontracts.ErrActivationAlreadyHandled) {
			o.emitActivationFailure(ctx, build.ID, activationErr)
		}
		return activationErr
	}

	// Phase 2 succeeded -- transition RELEASING -> SUCCEEDED (inside lock to handle races)
	if err := o.finalizer().succeed(ctx, build); err != nil {
		return fmt.Errorf("retry release activation: %w", err)
	}
	return nil
}
