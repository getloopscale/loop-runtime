// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The guards of a retirement, each broken alone.
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "a retire is taken at a key not newer than the release", Edits: []mutationtest.Edit{{File: "retire.go",
			From: "if current != nil && !want.newerThan(keyOf(current)) {", To: "if false && current != nil && !want.newerThan(keyOf(current)) {"}},
			CaughtBy: []string{"TestAgentNeverRetiresAReleaseAtOrAboveTheRetirementsKey"},
			Cause:    "want one defer of"},
		{Name: "a retire takes the retirement under way back to an older key", Edits: []mutationtest.Edit{{File: "retire.go",
			From: "if ok && under.internal().newerThan(want) {", To: "if false && ok && under.internal().newerThan(want) {"}},
			CaughtBy: []string{"TestAgentNeverRetiresBelowTheRetirementUnderWay"},
			Cause:    "want it to mention"},
		{Name: "a retire of an epoch the cell does not authorize is failed", Edits: []mutationtest.Edit{{File: "retire.go",
			From: "\t\tif why.fail {", To: "\t\tif false && why.fail {"}},
			CaughtBy: []string{"TestAgentNeverRetiresBelowTheEpochTheCellAuthorizes"},
			Cause:    "want one defer of"},
		{Name: "a retirement is confirmed before the cell ended it", Edits: []mutationtest.Edit{{File: "retire.go",
			From: "\tcase !done:\n", To: "\tcase false && !done:\n"}},
			CaughtBy: []string{"TestAgentConfirmsARetirementOnlyOnceTheCellRetiredTheEnvironment"}},
		{Name: "a retire is compared with another environment's release", Edits: []mutationtest.Edit{{File: "retire.go",
			From: "if current != nil && current.Spec.Identity != t.identity {", To: "if false && current != nil && current.Spec.Identity != t.identity {"}},
			CaughtBy: []string{"TestAgentRetiresOnlyTheEnvironmentsOwnRelease"}},
		{Name: "a retire crosses the restore fence", Edits: []mutationtest.Edit{{File: "retire.go",
			From: "fence = max(fence, generationOf(current))", To: "fence = max(fence, 0)"}},
			CaughtBy: []string{"TestAgentNeverRetiresAcrossTheRestoreFence"},
			Cause:    "want one defer of"},
		{Name: "a tombstone refuses the deletion's retire claimed again", Edits: []mutationtest.Edit{{File: "agent.go",
			From: "DeletedUpToEpoch >= cmd.PlacementEpoch && cmd.Kind != cellapi.CommandRetire:", To: "DeletedUpToEpoch >= cmd.PlacementEpoch:"}},
			CaughtBy: []string{"TestAgentRetiresATombstonedEnvironmentAgain"}},
		{Name: "the registration's restore generation does not fence a retire", Edits: []mutationtest.Edit{{File: "retire.go",
			From: "\tfence := t.restoreGeneration\n", To: "\tfence := int64(0)\n"}},
			CaughtBy: []string{"TestAgentNeverRetiresBelowTheRegistrationsRestoreGeneration"},
			Cause:    "want one defer of"},
		{Name: "a cell the environment moved out of defers its retire", Edits: []mutationtest.Edit{{File: "agent.go",
			From: "case cmd.PlacementEpoch > reg.Spec.Epoch && cmd.Kind != cellapi.CommandRetire:", To: "case cmd.PlacementEpoch > reg.Spec.Epoch:"}},
			CaughtBy: []string{"TestAgentRetiresACellTheEnvironmentMovedOutOf"},
			Cause:    "want one confirmation of the retirement"},
		{Name: "a retirement is confirmed on another route", Edits: []mutationtest.Edit{{File: "agent.go",
			From: "\t\tcase o.retired:\n", To: "\t\tcase false && o.retired:\n"}},
			CaughtBy: []string{"TestAgentConfirmsTheRetirementOfAnEnvironmentItNeverHeld"}},
	})
}
