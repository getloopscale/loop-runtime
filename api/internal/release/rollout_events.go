// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/getloopscale/loop-runtime/api/internal/events"
)

// rollout_events.go — argo-rollouts-progressive-delivery-plan T4.1.
//
// rollout.aborted (TERMINAL) is emitted when a canary release fails: it
// replaces deploy.completed in the abort path, the stream closes, and the CLI
// exits with code 3 (deploy failure).
//
// Schema (rollout.aborted.data):
//   {
//     "reason": "analysis-failed",  // "analysis-failed" | "pod-unhealthy" | "user-aborted" | "progress-deadline-exceeded"
//     "reason_code": "ANALYSIS_FAILED",  // events.FailureReason
//     "step": 3,     // absent when the emitter did not observe the step
//     "weight": 20,  // absent when the emitter did not observe the weight
//     "message": "success-rate dropped below 0.90 threshold"
//   }
//
// The plan also specified a non-terminal rollout.step progress event, and the
// CLI renders one if it arrives, but nothing in the API observes canary step
// progression, so nothing emits it. Its helper had no caller and was removed;
// emitting rollout.step needs a producer that watches Rollout steps first.

// RolloutAbortedEvent is the JSON payload of an SSE rollout.aborted event.
type RolloutAbortedEvent struct {
	Reason     string               `json:"reason"`
	ReasonCode events.FailureReason `json:"reason_code"`
	// Step and Weight are what the canary had reached when it aborted. Nil when the
	// emitter did not observe them: a 0 would tell the user the canary never took
	// traffic.
	Step    *int   `json:"step,omitempty"`
	Weight  *int   `json:"weight,omitempty"`
	Message string `json:"message"`
}

// canaryAbortCode is the FailureReason of a rollout.aborted reason.
func canaryAbortCode(reason string) events.FailureReason {
	switch reason {
	case "analysis-failed":
		return events.FailureAnalysis
	case "user-aborted":
		return events.FailureUserAborted
	case "progress-deadline-exceeded":
		return events.FailureProgressDeadline
	default:
		return events.FailurePodUnhealthy
	}
}

// EmitRolloutAborted emits a TERMINAL rollout.aborted event. Causes the SSE
// stream to close (registered as terminal in stream_handler.go). CLI exits
// with code 3 (deploy failure).
func EmitRolloutAborted(
	ctx context.Context,
	logger *slog.Logger,
	eventStore ReleaseActivationEventStore,
	buildID string,
	ev RolloutAbortedEvent,
) error {
	if ev.ReasonCode == "" {
		ev.ReasonCode = canaryAbortCode(ev.Reason)
	}
	if !ev.ReasonCode.Valid() {
		return fmt.Errorf("rollout.aborted: reason_code %q is not a FailureReason", ev.ReasonCode)
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal rollout.aborted: %w", err)
	}
	if _, err := eventStore.Append(ctx, buildID, "rollout.aborted", data); err != nil {
		if logger != nil {
			logger.Error("failed to emit rollout.aborted",
				"build_id", buildID,
				"reason", ev.Reason,
				"error", err)
		}
		return fmt.Errorf("append rollout.aborted: %w", err)
	}
	return nil
}
