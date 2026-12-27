// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls of the wrapper's guards (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "the program starts without an admission", Edits: []mutationtest.Edit{
		{File: "main.go", From: "\t\tif !admitted {", To: "\t\tif !admitted && false {"}},
		CaughtBy: []string{"TestAPodNotAdmittedNeverRunsTheProgram"},
		Cause:    "want 75"},
	{Name: "the stop is not forwarded", Edits: []mutationtest.Edit{
		{File: "main.go", From: "\t\t\t_ = cmd.Process.Signal(sig)", To: "\t\t\t_ = sig"}},
		CaughtBy: []string{"TestTheWrapperForwardsTheStopToTheProgram"},
		Cause:    "did not forward SIGTERM"},
	{Name: "an undecided gate is taken as a refusal", Edits: []mutationtest.Edit{
		{File: "main.go", From: "\t\tif !errors.Is(err, errRetry) {", To: "\t\tif true {"}},
		CaughtBy: []string{"TestTheWrapperAsksAgainWhileTheGateCannotDecide"},
		Cause:    "want 0 after 3"},
	{Name: "a refused request is asked again", Edits: []mutationtest.Edit{
		{File: "main.go", From: "\t\treturn false, fmt.Errorf(\"the run gate refused the request: %d %s\", resp.StatusCode, body)", To: "\t\treturn false, fmt.Errorf(\"%w: %d %s\", errRetry, resp.StatusCode, body)"}},
		CaughtBy: []string{"TestTheWrapperAsksAgainWhileTheGateCannotDecide"},
		Cause:    "want once"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.RunWith(t, mutationtest.Config{MutantTimeout: 2 * time.Minute}, mutants)
}
