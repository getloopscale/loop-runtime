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
		{Name: "an ExternalName Service is admitted under any name", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "(object.metadata.name == 'interceptor') == (has(object.spec.type) && object.spec.type == 'ExternalName') &&", To: "(object.metadata.name != 'interceptor' || (has(object.spec.type) && object.spec.type == 'ExternalName')) &&"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes an ExternalName Service under another name"},
		{Name: "the interceptor Service may select pods", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "(object.metadata.name == 'interceptor') == (has(object.spec.type) && object.spec.type == 'ExternalName') &&", To: "(!(has(object.spec.type) && object.spec.type == 'ExternalName') || object.metadata.name == 'interceptor') &&"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes an interceptor Service that selects pods"},
		{Name: "the interceptor Service may name any host", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "(has(object.spec.externalName) && object.spec.externalName == 'keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local')", To: "true"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes the interceptor Service naming a host outside the cell"},
		{Name: "the operator cannot create an event", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "  - apiGroups: [\"events.k8s.io\"]\n    resources: [\"events\"]\n    verbs: [\"create\", \"patch\"]\n", To: "  - apiGroups: [\"events.k8s.io\"]\n    resources: [\"events\"]\n    verbs: [\"patch\"]\n"}},
			CaughtBy: []string{"TestOperatorReportsANewerStatusSchemaAsItsServiceAccount"},
			Cause:    "no matching NewerStatusSchema event in namespace refusal-event within 30s (0 of that reason"},
		{Name: "the operator cannot patch an event into a series", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "  - apiGroups: [\"events.k8s.io\"]\n    resources: [\"events\"]\n    verbs: [\"create\", \"patch\"]\n", To: "  - apiGroups: [\"events.k8s.io\"]\n    resources: [\"events\"]\n    verbs: [\"create\"]\n"}},
			CaughtBy: []string{"TestOperatorReportsANewerStatusSchemaAsItsServiceAccount"},
			Cause:    "no matching NewerStatusSchema event in namespace refusal-event within 30s (1 of that reason"},
	})
}
