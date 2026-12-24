// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package crdgeneration_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

const (
	policyFile = "../../../charts/loop-runtime-admission-policies/templates/vap-crd-forward-only.yaml"
	valuesFile = "../../../charts/loop-runtime-admission-policies/values.yaml"
	releaseCRD = "../../config/crd/bases/runtime.getloopscale.com_environmentreleases.yaml"
	releaseTpl = "../../../charts/loop-runtime-crds/templates/environmentreleases.yaml"
)

// The negative controls: each mutant breaks one guard and names the tests that must fail with
// it, and what they must say (see package mutationtest). The ratchet mutants edit the source
// at its current generation, so they move with the marker of EnvironmentRelease.
var mutants = []mutationtest.Mutant{
	{Name: "a CRD of the group is created without a generation", Edits: []mutationtest.Edit{
		{File: policyFile, From: "variables.generation > 0\n        || (request.operation == 'UPDATE'", To: "request.operation == 'CREATE'\n        || (request.operation == 'UPDATE'"}},
		CaughtBy: []string{"TestCRDOfTheGroupNeedsASchemaGeneration"},
		Cause:    "noannotation: create returned <nil>"},
	{Name: "a write lowers the generation", Edits: []mutationtest.Edit{
		{File: policyFile, From: "variables.generation >= variables.previous", To: "variables.generation >= 0"}},
		CaughtBy: []string{"TestCRDSchemaGenerationNeverGoesDown", "TestRollbackOfTheCRDReleaseIsRefused"},
		Cause:    "lowering the generation returned <nil>"},
	{Name: "a new spec is written under the same generation", Edits: []mutationtest.Edit{
		{File: policyFile, From: "|| object.spec == oldObject.spec", To: "|| true"}},
		CaughtBy: []string{"TestCRDSchemaGenerationNeverGoesDown", "TestRollbackOfTheCRDReleaseIsRefused"},
		Cause:    "a new spec under generation 3 returned <nil>"},
	{Name: "a generation with a leading zero is read as a number", Edits: []mutationtest.Edit{
		{File: policyFile, From: "variables.present && object.metadata.annotations[variables.key].matches('^[1-9][0-9]{0,17}$')", To: "variables.present && object.metadata.annotations[variables.key].matches('^[0-9]+$')"}},
		CaughtBy: []string{"TestCRDOfTheGroupNeedsASchemaGeneration"},
		Cause:    "leadingzero: create returned <nil>"},
	{Name: "a CRD from before the policy is adopted with an unreadable generation", Edits: []mutationtest.Edit{
		{File: policyFile, From: "(!variables.present || variables.kept)", To: "true"}},
		CaughtBy: []string{"TestCRDWrittenBeforeThePolicyIsAdoptedThenHeld"},
		Cause:    "adopting a CRD from before the policy at generation \"01\" returned <nil>"},
	{Name: "a CRD from before the policy cannot be written without a generation", Edits: []mutationtest.Edit{
		{File: policyFile, From: "|| (request.operation == 'UPDATE' && variables.previous == 0 && (!variables.present || variables.kept))", To: "|| false"}},
		CaughtBy: []string{"TestCRDWrittenBeforeThePolicyIsAdoptedThenHeld", "TestGuardedCRDsCanBeDeleted"},
		AnyCause: []string{"still without a generation, was refused", "the policy holds its finalizer"}},
	{Name: "an unreadable generation from before the policy holds its CRD's deletion", Edits: []mutationtest.Edit{
		{File: policyFile, From: "(!variables.present || variables.kept)", To: "!variables.present"}},
		CaughtBy: []string{"TestGuardedCRDsCanBeDeleted"},
		Cause:    "malformeds.runtime.getloopscale.com is still there 60s after its delete"},
	{Name: "the digest reads integers as floats", Edits: []mutationtest.Edit{
		{File: "ratchet_test.go", From: "\tdec.UseNumber()\n", To: "\n"}},
		CaughtBy: []string{"TestSpecDigestTellsLargeIntegersApart"},
		Cause:    "have one digest"},
	{Name: "the status subresource is not guarded", Edits: []mutationtest.Edit{
		{File: policyFile, From: `resources: ["customresourcedefinitions", "customresourcedefinitions/status"]`, To: `resources: ["customresourcedefinitions"]`}},
		CaughtBy: []string{"TestStatusWriteKeepsTheGeneration"},
		Cause:    "through the status subresource"},
	{Name: "the policy guards the CRDs of every group", Edits: []mutationtest.Edit{
		{File: policyFile, From: "expression: object.spec.group == 'runtime.getloopscale.com'", To: "expression: \"true\""}},
		CaughtBy: []string{"TestCRDOfTheGroupNeedsASchemaGeneration"},
		Cause:    "a CRD of another group was refused"},
	{Name: "the policy only warns", Edits: []mutationtest.Edit{
		{File: policyFile, From: "  validationActions:\n    - Deny\n", To: "  validationActions:\n    - Warn\n"}},
		CaughtBy: []string{"TestCRDOfTheGroupNeedsASchemaGeneration"},
		Cause:    "does not enforce the policy after 60s"},
	{Name: "the chart does not install the policy", Edits: []mutationtest.Edit{
		{File: valuesFile, From: "  crdForwardOnly: true\n", To: "  crdForwardOnly: false\n"}},
		CaughtBy: []string{"TestCRDOfTheGroupNeedsASchemaGeneration"},
		Cause:    "renders 0 objects named"},
	{Name: "the spec changes under the same generation in the source", Edits: []mutationtest.Edit{
		{File: releaseCRD, From: "    - jsonPath: .spec.epoch\n      name: Epoch\n", To: "    - jsonPath: .spec.epoch\n      name: ReleaseEpoch\n"}},
		CaughtBy: []string{"TestSchemaGenerationRisesWithEveryChangeOfTheSpec"},
		Cause:    "changed under schema generation"},
	{Name: "the generation rises without its spec recorded", Edits: []mutationtest.Edit{
		{File: releaseCRD, From: "    runtime.getloopscale.com/schema-generation: \"", To: "    runtime.getloopscale.com/schema-generation: \"9"}},
		CaughtBy: []string{"TestSchemaGenerationRisesWithEveryChangeOfTheSpec", "TestChartCarriesTheSchemaGenerationOfTheSource"},
		Cause:    "they must match"},
	{Name: "the chart does not carry the generation of the source", Edits: []mutationtest.Edit{
		{File: releaseTpl, From: "    runtime.getloopscale.com/schema-generation: \"", To: "    runtime.getloopscale.com/schema-generation-of: \""}},
		CaughtBy: []string{"TestChartCarriesTheSchemaGenerationOfTheSource"},
		Cause:    "run task helm:sync-crds"},
}

func TestMutationsAreCaught(t *testing.T) {
	// Each guard test starts its own API server; two mutants at a time keep a runner's
	// CPUs from being shared by more.
	mutationtest.RunWith(t, mutationtest.Config{Parallel: 2}, mutants)
}
