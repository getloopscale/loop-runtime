// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the canary, under the name of the
// guard of formal/delivery/ApplyDesign.tla it implements, and names the tests that must fail.
var mutants = []mutationtest.Mutant{
	{Name: "GPublishBeforeAdvance: a step is published before the last one is certified", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tif !s.certified(o) {\n\t\treturn Decision{Kind: Verify, Step: o.Step}\n\t}\n\tswitch s.Phase {",
			To: "\tif !s.certified(o) && s.Phase != PhaseProgress {\n\t\treturn Decision{Kind: Verify, Step: o.Step}\n\t}\n\tswitch s.Phase {"}},
		CaughtBy: []string{"TestEveryStepIsCertifiedBeforeTheNext", "TestCanaryRecoversFromMissingWeightedService"}},
	{Name: "GResumeExact: the recovery resumes before the frozen step is published again", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tif o.Step != s.Frozen {\n", To: "\t\tif o.Step != s.Frozen && false {\n"}},
		CaughtBy: []string{"TestCanaryRecoversFromMissingWeightedService"}},
	{Name: "GInvalidateOnLoss: evidence of another generation and object certifies", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "if e.Generation != s.Generation || e.UID != s.WeightedUID || !o.Present || o.UID != e.UID || o.Step != e.Step {", To: "if !o.Present || o.Step != e.Step {"}},
		CaughtBy: []string{"TestCanaryRecoversFromMissingWeightedService"},
		Cause:    "of an older generation certified"},
	{Name: "a loss freezes the step published, not the step certified", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tn.Frozen = s.Verified\n", To: "\t\tn.Frozen = s.Verified + 1\n"}},
		CaughtBy: []string{"TestCanaryRecoversFromMissingWeightedService", "TestWeightsThatAreNoStepAreALoss"}},
	{Name: "a loss in the middle of a recovery forgets the frozen step", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tif s.Phase == PhaseProgress {\n\t\tn.Phase = PhaseRecovering\n", To: "\tif true {\n\t\tn.Phase = PhaseRecovering\n"}},
		CaughtBy: []string{"TestCanaryRecoversFromMissingWeightedService", "TestLossDuringTheStartBringsBackStepZero"}},
	{Name: "weights that are no step are taken as served", Edits: []mutationtest.Edit{
		{File: "decide.go", From: " || o.Step < 0 {\n\t\treturn Decision{Kind: RecordLoss}", To: " {\n\t\treturn Decision{Kind: RecordLoss}"}},
		CaughtBy: []string{"TestWeightsThatAreNoStepAreALoss"}},
	{Name: "an object of another generation is bound", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "case o.CreatedFor == s.Generation && o.Step == 0:", To: "case o.Step >= 0:"}},
		CaughtBy: []string{"TestObjectOfAnotherGenerationIsNeverBound"}},
	{Name: "a step is certified on the evidence of another step", Edits: []mutationtest.Edit{
		{File: "decide.go", From: " || o.Step != e.Step {", To: " {"}},
		CaughtBy: []string{"TestCertificationNeedsTheStepThatIsPublished"}},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
