// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryprogress_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each rule of the tracker, removed or weakened, makes its own test fail for its own reason.
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "a standby is judged as a leader", Edits: []mutationtest.Edit{{File: "tracker.go", From: "	if !t.started {\n		return nil\n	}\n", To: ""}},
			CaughtBy: []string{"TestAStandbyAgentIsReady"}, Cause: "a standby agent is not ready"},
		{Name: "the bound never passes", Edits: []mutationtest.Edit{{File: "tracker.go", From: "if since := t.now().Sub(t.last); since > t.stale {", To: "if since := t.now().Sub(t.last); since > 1000*t.stale {"}},
			CaughtBy: []string{"TestTheLeaderIsReadyOnlyWhileTheGatewayAnswers", "TestFailedRoundsAreNoProgress"}, Cause: "ready after"},
		{Name: "the bound starts at the first answer, not at the start", Edits: []mutationtest.Edit{{File: "tracker.go", From: "t.started, t.last = true, t.now()", To: "t.started = true"}},
			CaughtBy: []string{"TestTheLeaderIsReadyOnlyWhileTheGatewayAnswers"}, Cause: "not ready within the bound of its start"},
		{Name: "an answer does not move the bound", Edits: []mutationtest.Edit{{File: "tracker.go", From: "	t.last = t.now()\n	LastProgress", To: "	LastProgress"}},
			CaughtBy: []string{"TestTheLeaderIsReadyOnlyWhileTheGatewayAnswers"}, Cause: "not ready right after an answer"},
		{Name: "a failed round is progress", Edits: []mutationtest.Edit{{File: "tracker.go", From: "	case err != nil:\n		Rounds.WithLabelValues(\"failed\").Inc()", To: "	case err != nil:\n		t.Progressed()\n		Rounds.WithLabelValues(\"failed\").Inc()"}},
			CaughtBy: []string{"TestFailedRoundsAreNoProgress"}, Cause: "ready after ten minutes of failed rounds"},
		{Name: "a failed round that claimed counts as delivered", Edits: []mutationtest.Edit{{File: "tracker.go", From: "	case err != nil:\n		Rounds.WithLabelValues(\"failed\").Inc()\n	case claimed > 0:", To: "	case claimed > 0:\n		Rounds.WithLabelValues(\"delivered\").Inc()\n	case err != nil:"}},
			CaughtBy: []string{"TestRoundsAreCountedByResult"}, Cause: "rounds delivered rose by 2, want 1"},
		{Name: "the last answer is not exported", Edits: []mutationtest.Edit{{File: "tracker.go", From: "	LastProgress.Set(float64(t.last.Unix()))\n", To: ""}},
			CaughtBy: []string{"TestTheLastAnswerIsExported"}, Cause: "last progress = 0"},
	})
}
