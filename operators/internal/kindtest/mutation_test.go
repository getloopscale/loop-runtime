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
		CaughtBy: []string{"TestEveryOperatorWriteReachesTheBarrier", "TestAnalysisRunNeverOutlivesDeletion"},
		Cause:    "an AnalysisRun without an attempt was not refused by the barrier"},
	{Name: "the barrier selects namespaces by the environment label", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: "selector := &metav1.LabelSelector{}",
			To: "selector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: EnvironmentLabel, Operator: metav1.LabelSelectorOpExists}}}"}},
		CaughtBy: []string{"TestEveryOperatorWriteReachesTheBarrier"},
		Cause:    "in a namespace without the environment label was not refused by the barrier"},
	{Name: "the barrier fences the platform namespace", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: "if len(platform) > 0 {", To: "if len(platform) > 0 && false {"}},
		CaughtBy: []string{"TestEveryOperatorWriteReachesTheBarrier"},
		Cause:    "the barrier refused the operator's write in the platform namespace"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.RunWith(t, mutationtest.Config{Tags: []string{"kind"}, Parallel: 1}, mutants)
}
