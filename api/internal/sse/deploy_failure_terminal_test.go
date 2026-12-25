// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sse

import "testing"

// A deploy ended by any of its failure events closes the stream: the stream kept
// waiting after a failed push, which ends the deploy with deploy.delivery_failed
// alone, and after the reaper's deploy.failed.
func TestEveryDeployFailureEndsTheStream(t *testing.T) {
	for _, eventType := range []string{"deploy.sync_failed", "deploy.delivery_failed", "deploy.git_push_failed", "deploy.failed"} {
		if !isStreamTerminalEvent(eventType) {
			t.Errorf("%s does not end the stream", eventType)
		}
	}
}
