// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package runagent_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls of the agent's guards (see package mutationtest), each named by the
// action of formal/runs/WorkflowRun.tla it keeps.
var mutants = []mutationtest.Mutant{
	{Name: "a report the API did not take lets go", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "\tif outcome != cellapi.OutcomeAccepted {", To: "\tif outcome != cellapi.OutcomeAccepted && false {"}},
		CaughtBy: []string{"TestRunFactAcceptedAfterReportsArriveAheadOutOfOrder"}, Cause: "did not take"},
	{Name: "every report under one ID", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "ReportID: uuid.NewString(),", To: `ReportID: "one",`}},
		CaughtBy: []string{"TestRunFactAcceptedAfterReportsArriveAheadOutOfOrder"}, Cause: "want a new one each"},
	{Name: "the loss without reading the status again", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "return wr == nil || wr.Status.JobCondition == nil || wr.Status.JobCondition.JobUID != bound, nil", To: "return wr == nil || true, nil"}},
		CaughtBy: []string{"TestTheLossIsReportedOnlyAfterTheStatusIsReadAgain"}, Cause: "with the condition copied true"},
	{Name: "a report before any acknowledgement", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "\tif open.AckedGeneration < cellapi.RunGenerationCreate {", To: "\tif false {"}},
		CaughtBy: []string{"TestARunIsReportedOnlyAfterAnAcknowledgement"}, Cause: "before any acknowledgement"},
	{Name: "a pod on a node that went is not lost", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "\tcase apierrors.IsNotFound(err):\n\t\treturn cellapi.PodOutcomeLost, nil", To: "\tcase apierrors.IsNotFound(err):\n\t\treturn \"\", nil"}},
		CaughtBy: []string{"TestAPodOnANodeThatWentIsReportedLost"}, Cause: "node-gone"},
	{Name: "the Job goes before the API holds its condition", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "\tif terminal(job) && !(", To: "\tif false && !("}},
		CaughtBy: []string{"TestTheJobIsLetGoOnlyOnceTheAPIHoldsItsCondition"}, AnyCause: []string{"a_condition_the_API_did_not_take", "a_condition_not_copied_yet"}},
	{Name: "the Job goes with its pods still there", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "job.DeletionTimestamp == nil || len(o.pods) > 0 ||", To: "job.DeletionTimestamp == nil ||"}},
		CaughtBy: []string{"TestTheJobIsLetGoOnlyOnceTheAPIHoldsItsCondition"}, Cause: "a_pod_still_there"},
	{Name: "an open run's WorkflowRun is collected", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "\t\tif err != nil || open {", To: "\t\tif err != nil || open && false {"}},
		CaughtBy: []string{"TestARunReleasedByTheAPIIsCollected", "TestTheCreateWritesOneWorkflowRunAndAcknowledgesItsUID"}, AnyCause: []string{"was deleted", "wrote"}},
	{Name: "a snapshot that is not its digest's", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "\tif hex.EncodeToString(sum[:]) != cmd.SnapshotDigest {", To: "\tif false && hex.EncodeToString(sum[:]) != cmd.SnapshotDigest {"}},
		CaughtBy: []string{"TestACommandTheAgentRefusesStaysUnacknowledged"}, Cause: "not_its_digest's"},
	{Name: "the stop acknowledged without its UID", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "\t\treturn a.cfg.Gateway.AcknowledgeRun(ctx, cmd.RunID, cellapi.RunAcknowledgement{Generation: cmd.Generation, WorkflowRunUID: uid})", To: "\t\treturn a.cfg.Gateway.AcknowledgeRun(ctx, cmd.RunID, cellapi.RunAcknowledgement{Generation: cmd.Generation, WorkflowRunUID: uid[:0]})"}},
		CaughtBy: []string{"TestTheStopIsAcknowledgedUnderTheUIDItWasWrittenTo"}, Cause: "under wr-1"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
