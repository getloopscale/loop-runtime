// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each report the agent's readiness rests on (#1395), removed or misplaced, makes its own
// test fail for its own reason.
func TestProgressMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "a claim is no answer", Edits: []mutationtest.Edit{{File: "agent.go", From: "		return 0, notServed(fmt.Errorf(\"claim: %w\", err))\n	}\n	a.cfg.Progress.Progressed()\n", To: "		return 0, notServed(fmt.Errorf(\"claim: %w\", err))\n	}\n"}},
			CaughtBy: []string{"TestAgentReportsEachAnswerOfTheGateway"}, Cause: "an empty claim"},
		{Name: "a failed claim is an answer", Edits: []mutationtest.Edit{{File: "agent.go", From: "	if err != nil {\n		return 0, notServed(fmt.Errorf(\"claim: %w\", err))", To: "	if err != nil {\n		a.cfg.Progress.Progressed()\n		return 0, notServed(fmt.Errorf(\"claim: %w\", err))"}},
			CaughtBy: []string{"TestAgentReportsEachAnswerOfTheGateway"}, Cause: "a failed claim"},
		{Name: "an accepted reply is no answer", Edits: []mutationtest.Edit{{File: "agent.go", From: "	case err == nil:\n		a.cfg.Progress.Progressed()\n", To: "	case err == nil:\n"}},
			CaughtBy: []string{"TestAgentReportsEachAnswerOfTheGateway"}, Cause: "a claim and its acknowledgement"},
		{Name: "a claim found not current is no answer", Edits: []mutationtest.Edit{{File: "agent.go", From: "	case code == cellapi.CodeClaimNotCurrent:\n		a.cfg.Progress.Progressed()\n", To: "	case code == cellapi.CodeClaimNotCurrent:\n"}},
			CaughtBy: []string{"TestAgentReportsEachAnswerOfTheGateway"}, Cause: "refused with claim_not_current"},
		{Name: "a refusal of the outbox is no answer", Edits: []mutationtest.Edit{{File: "agent.go", From: "	case code != \"\":\n		a.cfg.Progress.Progressed()\n", To: "	case code != \"\":\n"}},
			CaughtBy: []string{"TestAgentReportsEachAnswerOfTheGateway"}, Cause: "a reply refused with"},
		{Name: "a reply whose outcome stayed unknown is an answer", Edits: []mutationtest.Edit{{File: "agent.go", From: "		log.Error(err, \"the reply's outcome is unknown\")", To: "		a.cfg.Progress.Progressed()\n		log.Error(err, \"the reply's outcome is unknown\")"}},
			CaughtBy: []string{"TestAgentReportsEachAnswerOfTheGateway"}, Cause: "outcome stayed unknown"},
		{Name: "a cell refused is an answer", Edits: []mutationtest.Edit{{File: "agent.go", From: "	case code == cellapi.CodeUnauthenticated || code == cellapi.CodeForbidden:\n		return notServed(err)", To: "	case code == cellapi.CodeUnauthenticated || code == cellapi.CodeForbidden:\n		a.cfg.Progress.Progressed()\n		return notServed(err)"}},
			CaughtBy: []string{"TestAgentReportsEachAnswerOfTheGateway"}, Cause: "found the cell refused"},
		{Name: "the start is not reported", Edits: []mutationtest.Edit{{File: "agent.go", From: "	a.cfg.Progress.Started()\n", To: ""}},
			CaughtBy: []string{"TestAgentReportsItsStartAndRounds"}, Cause: "started 0 times"},
		{Name: "rounds are not reported", Edits: []mutationtest.Edit{{File: "agent.go", From: "		a.cfg.Progress.RoundEnded(n, err)\n", To: ""}},
			CaughtBy: []string{"TestAgentReportsItsStartAndRounds"}, Cause: "rounds []"},
	})
}
