// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package workflowrun_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

const runPolicyTemplate = "../../../charts/loop-runtime-admission-policies/templates/vap-cell-delivery.yaml"

// The negative controls: each mutant breaks one guard of the operator or of the run's
// admission policy and names the tests that must fail with it (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "the condition is not copied first", Edits: []mutationtest.Edit{
		{File: "controller.go", From: "if done, err := r.persistCondition(ctx, wr, job); done || err != nil {", To: "if done, err := false, error(nil); done || err != nil {"}},
		CaughtBy: []string{"TestTheConditionIsCopiedBeforeAnythingDeletesTheJob", "TestTheStopDeletesTheJobAndKeepsItsCondition"},
		AnyCause: []string{"the condition is", "the condition of the terminating Job"}},
	{Name: "a lost Job is created again", Edits: []mutationtest.Edit{
		{File: "controller.go", From: `case job == nil && wr.Status.JobUID != "":`, To: "case false:"}},
		CaughtBy: []string{"TestALostJobIsNeverCreatedAgain"},
		Cause:    "the lost Job was created again"},
	{Name: "the Job is released before it is persisted", Edits: []mutationtest.Edit{
		{File: "controller.go", From: "case wr.Status.JobUID == \"\":\n\t\treturn ctrl.Result{}, r.adopt(ctx, wr, job)", To: "case wr.Status.JobUID == \"\":\n\t\treturn ctrl.Result{}, r.release(ctx, wr, job)"}},
		CaughtBy: []string{"TestTheOperatorReleasesOnlyTheJobItPersisted"},
		AnyCause: []string{"the second step persists", "record the release"}},
	{Name: "a Job at the name is the run's whoever owns it", Edits: []mutationtest.Edit{
		{File: "controller.go", From: "return owner != nil && owner.UID == wr.UID &&", To: "return true || owner != nil && owner.UID == wr.UID &&"}},
		CaughtBy: []string{"TestAForeignJobAtTheRunsNameIsLeftAlone"},
		Cause:    "persisted the foreign Job"},
	{Name: "the stop deletes any Job at the name", Edits: []mutationtest.Edit{
		{File: "controller.go", From: "if string(job.UID) != wr.Status.JobUID && !r.controls(wr, job) {", To: "if false {"}},
		CaughtBy: []string{"TestAForeignJobAtTheRunsNameIsLeftAlone"},
		Cause:    "the stop deleted a Job the run does not control"},
	{Name: "an unsuspended Job is adopted", Edits: []mutationtest.Edit{
		{File: "controller.go", From: "if job.Spec.Suspend == nil || !*job.Spec.Suspend {", To: "if false {"}},
		CaughtBy: []string{"TestARunningJobThatWasNeverPersistedIsNotAdopted"},
		Cause:    "adopted the unsuspended Job"},
	{Name: "the network policies are not checked", Edits: []mutationtest.Edit{
		{File: "controller.go", From: "if err := r.Policy.Verify(ctx, wr.Namespace); err != nil {", To: "if err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestARunIsNotReleasedIntoANamespaceWhosePoliciesDrifted"},
		Cause:    "want the drift"},
	{Name: "a run goes into any namespace", Edits: []mutationtest.Edit{
		{File: runPolicyTemplate, From: `    - expression: "params.spec.role == 'Run'"`, To: `    - expression: "true || params.spec.role == 'Run'"`}},
		CaughtBy: []string{"TestEachIdentityWritesOnlyItsPartOfARun"},
		Cause:    "belongs in the Run namespace"},
	{Name: "a run names any environment", Edits: []mutationtest.Edit{
		{File: runPolicyTemplate, From: `    - expression: "variables.run.spec.identity == params.spec.identity"`, To: `    - expression: "true || variables.run.spec.identity == params.spec.identity"`}},
		CaughtBy: []string{"TestEachIdentityWritesOnlyItsPartOfARun"},
		Cause:    "names another tenant"},
	{Name: "the agent creates a run without its finalizer", Edits: []mutationtest.Edit{
		{File: runPolicyTemplate, From: "variables.finalizers == ['runtime.getloopscale.com/run-reservation']", To: "true"}},
		CaughtBy: []string{"TestEachIdentityWritesOnlyItsPartOfARun"},
		Cause:    "reservation finalizer alone"},
	{Name: "the agent adds finalizers to a run", Edits: []mutationtest.Edit{
		{File: runPolicyTemplate, From: "variables.finalizers == variables.oldFinalizers || variables.finalizers.size() == 0", To: "true"}},
		CaughtBy: []string{"TestEachIdentityWritesOnlyItsPartOfARun"},
		Cause:    "only to release it"},
	{Name: "the agent changes a run's Job", Edits: []mutationtest.Edit{
		{File: runPolicyTemplate, From: "object.spec == oldObject.spec &&", To: "true || object.spec == oldObject.spec &&"}},
		CaughtBy: []string{"TestTheAgentOnlyLetsGoOfTheRunsFinalizers"},
		Cause:    "the agent relabels the Job"},
	{Name: "the agent adds or removes any finalizer", Edits: []mutationtest.Edit{
		{File: runPolicyTemplate, From: "variables.finalizers.all(f, f in variables.oldFinalizers) &&", To: "true || variables.finalizers.all(f, f in variables.oldFinalizers) &&"}},
		CaughtBy: []string{"TestTheAgentOnlyLetsGoOfTheRunsFinalizers"},
		Cause:    "only removes the run's"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
