// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package rungate_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls of the gate's identification of the caller (see package
// mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a token of any audience", Edits: []mutationtest.Edit{
		{File: "server.go", From: "!status.Authenticated || !contains(status.Audiences, Audience)", To: "!status.Authenticated"}},
		CaughtBy: []string{"TestTheGateRefusesACallerThatIsNotAPodOfTheRun"}, Cause: "a_token_for_another_audience"},
	{Name: "a pod recreated under the name", Edits: []mutationtest.Edit{
		{File: "server.go", From: "if string(pod.UID) != podUID {", To: "if false {"}},
		CaughtBy: []string{"TestTheGateRefusesACallerThatIsNotAPodOfTheRun"}, Cause: "a_token_of_a_pod_recreated_under_the_name"},
	{Name: "a Job of anyone", Edits: []mutationtest.Edit{
		{File: "server.go", From: "owner == nil || owner.UID != wr.UID || wr.Spec.RunID != runID", To: "owner == nil && false"}},
		CaughtBy: []string{"TestTheGateRefusesACallerThatIsNotAPodOfTheRun"}, Cause: "a_Job_the_WorkflowRun_does_not_control"},
	{Name: "a gone object is taken as unavailable", Edits: []mutationtest.Edit{
		{File: "server.go", From: "\tif client.IgnoreNotFound(err) == nil {", To: "\tif false {"}},
		CaughtBy: []string{"TestTheGateRefusesACallerThatIsNotAPodOfTheRun"}, Cause: "a_WorkflowRun_gone"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
