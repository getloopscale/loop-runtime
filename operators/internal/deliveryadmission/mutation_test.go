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
		{Name: "the release's restore generation may go down", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `        request.operation != 'UPDATE' ||
        (has(object.spec.restoreGeneration) ? object.spec.restoreGeneration : 1) >=`, To: `        true ||
        (has(object.spec.restoreGeneration) ? object.spec.restoreGeneration : 1) >=`}},
			CaughtBy: []string{"TestFencedReleaseRefusesAnOlderWrite"},
			Cause:    "an older agent's apply, without the field, of a newer revision: allowed"},
		{Name: "the fence must raise the revision", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `"request.operation != 'UPDATE' || !variables.contentChanged || object.spec.revision > oldObject.spec.revision"`, To: `"request.operation != 'UPDATE' || !variables.specChanged || object.spec.revision > oldObject.spec.revision"`}},
			CaughtBy: []string{"TestFencedReleaseRefusesAnOlderWrite"},
			Cause:    "the fence raises the generation under the same revision: admission"},
		{Name: "the registration's restore generation may go down", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `    - expression: >-
        (has(object.spec.restoreGeneration) ? object.spec.restoreGeneration : 1) >=`, To: `    - expression: >-
        true || (has(object.spec.restoreGeneration) ? object.spec.restoreGeneration : 1) >=`}},
			CaughtBy: []string{"TestFencedRegistrationRefusesAnOlderWrite"},
			Cause:    "did not refuse its probe"},
		{Name: "anyone deletes a release", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `        request.userInfo.username in ['system:serviceaccount:kube-system:namespace-controller', 'system:kube-controller-manager'] &&
        has(namespaceObject.metadata.deletionTimestamp)`, To: `        has(namespaceObject.metadata.deletionTimestamp) || true`}},
			CaughtBy: []string{"TestOnlyTheNamespaceControllerDeletesAReleaseOfANamespaceGoingAway"},
			Cause:    "did not refuse its probe"},
		{Name: "the namespace controller deletes a release of a live namespace", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `        request.userInfo.username in ['system:serviceaccount:kube-system:namespace-controller', 'system:kube-controller-manager'] &&
        has(namespaceObject.metadata.deletionTimestamp)`, To: `        request.userInfo.username in ['system:serviceaccount:kube-system:namespace-controller', 'system:kube-controller-manager']`}},
			CaughtBy: []string{"TestOnlyTheNamespaceControllerDeletesAReleaseOfANamespaceGoingAway"},
			Cause:    "the namespace controller deletes the release of a live namespace: allowed"},
		{Name: "the agent may delete a release", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "resources: [\"environmentreleases\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\", \"update\", \"patch\"]", To: "resources: [\"environmentreleases\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\", \"update\", \"patch\", \"delete\"]"}},
			CaughtBy: []string{"TestOnlyTheNamespaceControllerDeletesAReleaseOfANamespaceGoingAway", "TestDeliveryIdentitiesHoldOnlyTheirAuthority", "TestMissingAdmissionParameterDeniesMutation"},
			Cause:    "agent deletes the release"},
		{Name: "the labels and annotations of a release have no byte budget", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `"!variables.metadataChanged || variables.metadataBytes <= 32768"`, To: `"true"`}},
			CaughtBy: []string{"TestAdmissionBindsNamespaceOwnerAndEpoch"},
			Cause:    "agent writes labels and annotations one byte over the budget"},
		{Name: "anyone with the right writes the leader generation", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `- expression: "request.userInfo.username == '{{ $operator }}'"
      message: "Only the cell operator writes the leader generation."`, To: `- expression: "true"
      message: "Only the cell operator writes the leader generation."`}},
			CaughtBy: []string{"TestOnlyTheOperatorRaisesTheLeaderGenerationByOne", "TestTwoAcquisitionsOnOneReadRaiseTheLeaderGenerationOnce"},
			Cause:    "the leader generation policy did not refuse its probe"},
		{Name: "the leader generation is deleted", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `- expression: "request.operation != 'DELETE'"`, To: `- expression: "true"`}},
			CaughtBy: []string{"TestOnlyTheOperatorRaisesTheLeaderGenerationByOne"},
			Cause:    "an administrator's delete: admission by loop-runtime-leader-generation: Only the cell operator writes the leader generation."},
		{Name: "the leader generation moves by more than one", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `int(object.data.generation) == int(oldObject.data.generation) + 1)`, To: `int(object.data.generation) > 0)`}},
			CaughtBy: []string{"TestOnlyTheOperatorRaisesTheLeaderGenerationByOne"},
			Cause:    "the operator's update past the next generation: allowed"},
		{Name: "the leader generation starts above 1", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `request.operation == 'CREATE' ? object.data.generation == '1' :`, To: `request.operation == 'CREATE' ? true :`}},
			CaughtBy: []string{"TestOnlyTheOperatorRaisesTheLeaderGenerationByOne"},
			Cause:    "the operator's create at 2: allowed"},
		{Name: "the leader generation holds more than the generation", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `has(object.data) && object.data.size() == 1 && 'generation' in object.data &&`, To: `has(object.data) && 'generation' in object.data &&`}},
			CaughtBy: []string{"TestOnlyTheOperatorRaisesTheLeaderGenerationByOne"},
			Cause:    "the operator's create with another key: allowed"},
		{Name: "the operator may not write the leader generation", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `(object.metadata.name.startsWith('barrier-') || object.metadata.name == 'loop-runtime-leader-generation'))`, To: `object.metadata.name.startsWith('barrier-'))`}},
			CaughtBy: []string{"TestOnlyTheOperatorRaisesTheLeaderGenerationByOne"},
			Cause:    "the operator's acquisition 1: generation 0"},
		{Name: "an acquisition raises the leader generation whatever it read", Edits: []mutationtest.Edit{
			{File: "../barrier/generation.go", From: "\tif err := g.Client.Update(ctx, cm); err != nil {\n", To: "\tcm.ResourceVersion = \"\"\n\tif err := g.Client.Update(ctx, cm); err != nil {\n"}},
			CaughtBy: []string{"TestTwoAcquisitionsOnOneReadRaiseTheLeaderGenerationOnce"},
			Cause:    "the counter is raised: the acquisition whose read the other one raised past got generation 0"},
		{Name: "a lost create race keeps a generation", Edits: []mutationtest.Edit{
			{File: "../barrier/generation.go", From: "\t\t\tif apierrors.IsAlreadyExists(err) {\n\t\t\t\treturn 0, fmt.Errorf(\"barrier: %w: %v\", ErrGenerationTaken, err)\n\t\t\t}\n", To: "\t\t\tif apierrors.IsAlreadyExists(err) {\n\t\t\t\treturn 1, nil\n\t\t\t}\n"}},
			CaughtBy: []string{"TestTwoAcquisitionsOnOneReadRaiseTheLeaderGenerationOnce"},
			Cause:    "the counter is created: the acquisition whose read the other one raised past got generation 1, <nil>"},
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
