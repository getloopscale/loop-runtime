// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each mutant breaks one guard in the production code; the tests named must fail with it.
// They share the kind cell, so they run one at a time, each against its own webhooks.
var mutants = []mutationtest.Mutant{
	{Name: "the barrier is registered for the core group only", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: `Rule:       admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced},`,
			To: `Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced},`}},
		CaughtBy: []string{"TestAnalysisRunNeverOutlivesDeletion"},
		Cause:    "the barrier never put the AnalysisRun CREATE on record"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.RunWith(t, mutationtest.Config{Tags: []string{"kind"}, Parallel: 1}, mutants)
}
