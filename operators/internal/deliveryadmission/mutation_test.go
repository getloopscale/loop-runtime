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
		{Name: "anyone records the outcome of a release's revision", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `- expression: "request.userInfo.username == '{{ $agent }}' || !variables.outcomeChanged"`, To: `- expression: "true"`}},
			CaughtBy: []string{"TestDeliveryIdentitiesHoldOnlyTheirAuthority"},
			Cause:    "operator records an outcome"},
		{Name: "a release records the outcome of any revision", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `        (object.status.candidateOutcome.epoch == object.spec.epoch &&
         object.status.candidateOutcome.revision == object.spec.revision)`, To: `        true`}},
			CaughtBy: []string{"TestDeliveryIdentitiesHoldOnlyTheirAuthority"},
			Cause:    "agent records the outcome of another revision"},
		{Name: "the agent writes any status field", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `- expression: "request.userInfo.username != '{{ $agent }}' || !variables.otherStatusChanged"`, To: `- expression: "true"`}},
			CaughtBy: []string{"TestDeliveryIdentitiesHoldOnlyTheirAuthority"},
			Cause:    "agent writes another status field with the outcome"},
		{Name: "the agent writes the revisions the operator restates", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: ` ||
         object.?status.?confirmedRevision != oldObject.?status.?confirmedRevision ||
         object.?status.?candidateRevision != oldObject.?status.?candidateRevision)`, To: `)`}},
			CaughtBy: []string{"TestDeliveryIdentitiesHoldOnlyTheirAuthority"},
			Cause:    "the operator restates from its record"},
		{Name: "the agent may not record an outcome", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: `    resources: ["environmentreleases/status"]
    verbs: ["patch"]`, To: `    resources: ["environmentreleases/finalizers"]
    verbs: ["patch"]`}},
			CaughtBy: []string{"TestDeliveryIdentitiesHoldOnlyTheirAuthority"},
			Cause:    "agent records the outcome of the spec's revision"},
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
		{Name: "the operator reads ConfigMaps across the cell", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: `resources: ["pods", "events"]`, To: `resources: ["pods", "events", "configmaps"]`}},
			CaughtBy: []string{"TestOperatorRoleIsTheTypeMatrix", "TestOperatorMayWriteWhatItRendersAndNothingAPlatformControllerWrites"},
			Cause:    "grants [get list watch] on configmaps; the type matrix derives []"},
		{Name: "the operator cannot delete a Job", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "resources: [\"jobs\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\", \"update\", \"patch\", \"delete\"]", To: "resources: [\"jobs\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\", \"update\", \"patch\"]"}},
			CaughtBy: []string{"TestOperatorRoleIsTheTypeMatrix", "TestOperatorMayWriteWhatItRendersAndNothingAPlatformControllerWrites"},
			Cause:    "grants [get list watch create update patch] on jobs.batch; the type matrix derives [get list watch create update patch delete]"},
		{Name: "the operator may update a promotion's AnalysisRun", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "resources: [\"analysisruns\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\"]", To: "resources: [\"analysisruns\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\", \"update\"]"}},
			CaughtBy: []string{"TestOperatorRoleIsTheTypeMatrix", "TestOperatorMayWriteWhatItRendersAndNothingAPlatformControllerWrites"},
			Cause:    "grants [get list watch create update] on analysisruns.argoproj.io; the type matrix derives [get list watch create]"},
		{Name: "the operator cannot create a Deployment", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "resources: [\"deployments\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\", \"update\", \"patch\", \"delete\"]", To: "resources: [\"deployments\"]\n    verbs: [\"get\", \"list\", \"watch\", \"update\", \"patch\", \"delete\"]"}},
			CaughtBy: []string{"TestOperatorRoleIsTheTypeMatrix", "TestOperatorMayWriteWhatItRendersAndNothingAPlatformControllerWrites"},
			Cause:    "the operator creates deployments.apps (Deployment from renderer)"},
	})
}
