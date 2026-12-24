// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The policies are chart templates, not Go: the mutants reach the tests through the chart
// copy celltest renders under a mutant.
const (
	releasePolicyTemplate = "../../../charts/loop-runtime-admission-policies/templates/vap-cell-delivery.yaml"
	deliveryRBACTemplate  = "../../../charts/loop-runtime-admission-policies/templates/rbac-cell-delivery.yaml"
)

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "the labels and annotations of a release have no byte budget", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `"!variables.metadataChanged || variables.metadataBytes <= 32768"`, To: `"true"`}},
			CaughtBy: []string{"TestAdmissionBindsNamespaceOwnerAndEpoch"},
			Cause:    "agent writes labels and annotations one byte over the budget"},
		{Name: "anyone with the right writes an ownership root", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `- expression: "request.userInfo.username == '{{ $operator }}'"
      message: "Only the cell operator writes an ownership root."`, To: `- expression: "true"
      message: "Only the cell operator writes an ownership root."`}},
			CaughtBy: []string{"TestOwnershipRootsAreTheCellOperatorsAlone"},
			Cause:    "did not refuse its probe"},
		{Name: "the operator may not update the finalizers of a root", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: `resources: ["ownershiproots/finalizers"]`, To: `resources: ["ownershiproots/status"]`}},
			CaughtBy: []string{"TestOwnershipRootsAreTheCellOperatorsAlone"},
			Cause:    "may update the finalizers of a root"},
	})
}
