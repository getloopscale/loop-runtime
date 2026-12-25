// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celltest_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "helm builds and renders the repository's chart in place", Edits: []mutationtest.Edit{
			{File: "celltest.go", From: "\tchart = ChartWorkingCopy(t, chart)\n", To: "\tif out, err := exec.Command(\"helm\", \"dependency\", \"build\", chart).CombinedOutput(); err != nil {\n\t\tt.Fatalf(\"%v: %s\", err, out)\n\t}\n"}},
			CaughtBy: []string{"TestHelmTemplateNeverWritesTheRepositoryChart"},
			Cause:    "rendering wrote in the repository's chart directories"},
	})
}
