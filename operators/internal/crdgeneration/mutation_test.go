// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package crdgeneration_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

const (
	policy     = "../../../charts/loop-runtime-admission-policies/templates/vap-crd-forward-only.yaml"
	values     = "../../../charts/loop-runtime-admission-policies/values.yaml"
	releases   = "../../config/crd/bases/runtime.getloopscale.com_environmentreleases.yaml"
	releaseTpl = "../../../charts/loop-runtime-crds/templates/environmentreleases.yaml"
)

// The negative controls: each mutant breaks one guard and names the tests that must fail with
// it, and what they must say (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a CRD of the group is created without a generation", Edits: []mutationtest.Edit{
		{File: policy, From: "- expression: variables.generation > 0 || (request.operation", To: "- expression: true || (request.operation"}},
		CaughtBy: []string{"TestCRDOfTheGroupNeedsASchemaGeneration", "TestCRDSchemaGenerationNeverGoesDown", "TestRollbackOfTheCRDReleaseIsRefused"},
		Cause:    "want the policy to refuse it"},
	{Name: "a write lowers the generation", Edits: []mutationtest.Edit{
		{File: policy, From: "variables.generation >= variables.previous", To: "variables.generation >= 0"}},
		CaughtBy: []string{"TestCRDSchemaGenerationNeverGoesDown", "TestRollbackOfTheCRDReleaseIsRefused"},
		Cause:    "helm rollback to generation 1 succeeded"},
	{Name: "a generation with a leading zero is read as a number", Edits: []mutationtest.Edit{
		{File: policy, From: "&& object.metadata.annotations[variables.key].matches('^[1-9][0-9]{0,17}$')", To: "&& object.metadata.annotations[variables.key].matches('^[0-9]+$')"}},
		CaughtBy: []string{"TestCRDOfTheGroupNeedsASchemaGeneration"},
		Cause:    "leading zero: create returned <nil>"},
	{Name: "a CRD written before the policy cannot be written without a generation", Edits: []mutationtest.Edit{
		{File: policy, From: "|| (request.operation == 'UPDATE' && variables.previous == 0)", To: "|| false"}},
		CaughtBy: []string{"TestCRDWrittenBeforeThePolicyIsAdoptedThenHeld"},
		Cause:    "still without a generation, was refused"},
	{Name: "the policy guards the CRDs of every group", Edits: []mutationtest.Edit{
		{File: policy, From: "expression: object.spec.group == 'runtime.getloopscale.com'", To: "expression: \"true\""}},
		CaughtBy: []string{"TestCRDOfTheGroupNeedsASchemaGeneration"},
		Cause:    "a CRD of another group was refused"},
	{Name: "the policy only warns", Edits: []mutationtest.Edit{
		{File: policy, From: "  validationActions:\n    - Deny\n", To: "  validationActions:\n    - Warn\n"}},
		CaughtBy: []string{"TestRollbackOfTheCRDReleaseIsRefused"},
		Cause:    "does not enforce the policy after 60s"},
	{Name: "the chart does not install the policy", Edits: []mutationtest.Edit{
		{File: values, From: "  crdForwardOnly: true\n", To: "  crdForwardOnly: false\n"}},
		CaughtBy: []string{"TestRollbackOfTheCRDReleaseIsRefused"},
		Cause:    "could not find template templates/vap-crd-forward-only.yaml"},
	{Name: "the spec changes under the same generation", Edits: []mutationtest.Edit{
		{File: releases, From: "    - jsonPath: .spec.epoch\n      name: Epoch\n", To: "    - jsonPath: .spec.epoch\n      name: ReleaseEpoch\n"}},
		CaughtBy: []string{"TestSchemaGenerationRisesWithEveryChangeOfTheSpec"},
		Cause:    "changed under schema generation 1"},
	{Name: "the generation rises without its spec recorded", Edits: []mutationtest.Edit{
		{File: releases, From: "    runtime.getloopscale.com/schema-generation: \"1\"\n", To: "    runtime.getloopscale.com/schema-generation: \"2\"\n"}},
		CaughtBy: []string{"TestSchemaGenerationRisesWithEveryChangeOfTheSpec", "TestChartCarriesTheSchemaGenerationOfTheSource"},
		Cause:    "records 1 specs for it"},
	{Name: "the chart does not carry the generation of the source", Edits: []mutationtest.Edit{
		{File: releaseTpl, From: "    runtime.getloopscale.com/schema-generation: \"1\"\n", To: ""}},
		CaughtBy: []string{"TestChartCarriesTheSchemaGenerationOfTheSource"},
		Cause:    "run task helm:sync-crds"},
}

func TestMutationsAreCaught(t *testing.T) {
	// Each guard test starts its own API server; two mutants at a time keep a runner's
	// CPUs from being shared by more.
	mutationtest.RunWith(t, mutationtest.Config{Parallel: 2}, mutants)
}
