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
	registryTemplate      = "../../../charts/loop-runtime-admission-policies/templates/vap-cell-registry.yaml"
	crdForwardTemplate    = "../../../charts/loop-runtime-admission-policies/templates/vap-crd-forward-only.yaml"
	deliveryController    = "../environment/environment_delivery.go"
)

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "the tenant controller writes the parameter without its finalizer", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "	want.Finalizers = []string{loopruntimev1.CellEnvironmentFinalizer}\n", To: ""}},
			CaughtBy: []string{"TestTheTenantControllerWritesTheParameterWithItsFinalizer"},
			Cause:    "created the parameter with the finalizers []"},
		{Name: "the tenant controller leaves an older parameter without its finalizer", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "		current.Finalizers = append(current.Finalizers, loopruntimev1.CellEnvironmentFinalizer)\n", To: ""}},
			CaughtBy: []string{"TestTheTenantControllerWritesTheParameterWithItsFinalizer"},
			Cause:    "want runtime.getloopscale.com/cell-environment back"},
		{Name: "the cell operator releases a live parameter", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "        has(oldObject.metadata.deletionTimestamp) &&\n        object.spec == oldObject.spec &&", To: "        object.spec == oldObject.spec &&"}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "the operator removes the finalizer of a live parameter"},
		{Name: "the cell operator swaps its finalizer for another on a live parameter", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "        has(oldObject.metadata.deletionTimestamp) &&\n        object.spec == oldObject.spec &&", To: "        object.spec == oldObject.spec &&"}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "the operator swaps its finalizer for another on a live parameter"},
		{Name: "the cell operator adds a finalizer to a live parameter", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "        has(oldObject.metadata.deletionTimestamp) &&\n        object.spec == oldObject.spec &&", To: "        object.spec == oldObject.spec &&"},
			{File: registryTemplate, From: "        object.metadata.?finalizers.orValue([]).all(f, f != 'runtime.getloopscale.com/cell-environment') &&\n", To: ""}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "the operator adds a finalizer to a live parameter"},
		{Name: "the cell operator changes the spec of a parameter it releases", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "        has(oldObject.metadata.deletionTimestamp) &&\n        object.spec == oldObject.spec &&", To: "        has(oldObject.metadata.deletionTimestamp) &&"},
			{File: registryTemplate, From: "        request.userInfo.username == '{{ $registry }}' ||\n        (request.operation == 'UPDATE' &&\n        object.spec == oldObject.spec &&", To: "        request.userInfo.username != 'system:serviceaccount:kube-system:generic-garbage-collector' ||\n        (request.operation == 'UPDATE' &&\n        object.spec == oldObject.spec &&"}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "the operator changes the spec of a parameter being deleted"},
		{Name: "the cell operator cannot update a parameter", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: `    verbs: ["get", "list", "watch", "update"]`, To: `    verbs: ["get", "list", "watch"]`}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "the operator removes its finalizer from a parameter being deleted"},
		{Name: "the cell operator may patch a parameter", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: `    verbs: ["get", "list", "watch", "update"]`, To: `    verbs: ["get", "list", "watch", "update", "patch"]`}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "by patch"},
		{Name: "the cell operator removes another finalizer with its own", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: " &&\n        oldObject.metadata.?finalizers.orValue([]).all(f, f == 'runtime.getloopscale.com/cell-environment' || f in object.metadata.?finalizers.orValue([])))", To: ")"}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "the operator removes both finalizers of a parameter being deleted"},
		{Name: "the cell operator annotates a parameter it releases", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "        object.metadata.?annotations.orValue({}) == oldObject.metadata.?annotations.orValue({}) &&\n        object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]) &&", To: "        object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]) &&"},
			{File: registryTemplate, From: "        object.metadata.?annotations.orValue({}) == oldObject.metadata.?annotations.orValue({}) &&\n        object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]))", To: "        object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]))"}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "the operator annotates a parameter being deleted"},
		{Name: "the cell operator gives an owner to a parameter it releases", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "        object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]) &&", To: "        true &&"},
			{File: registryTemplate, From: "        object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]))", To: "        true)"}},
			CaughtBy: []string{"TestTheCellOperatorOnlyReleasesAParameterBeingDeleted"},
			Cause:    "the operator gives an owner to a parameter being deleted"},
		{Name: "a twin may name preview beside a public entry point", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `has(object.spec.entryPoints) && object.spec.entryPoints == ['{{ .Values.cellDelivery.previewEntryPoint }}']`, To: `has(object.spec.entryPoints) && '{{ .Values.cellDelivery.previewEntryPoint }}' in object.spec.entryPoints`}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "with preview and a public one"},
		{Name: "a twin needs no ownership root", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "        !variables.previewTwin ||\n        (has(object.metadata.ownerReferences)", To: "        true ||\n        (has(object.metadata.ownerReferences)"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "a preview twin with no owner"},
		{Name: "a twin's instance ID may be any length", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "              size(r.match) == size('Host(`' + h + '`) && Header(`{{ .Values.cellDelivery.instanceHeader }}`, `') + 10 &&\n", To: ""}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "a second rule before the ID"},
		{Name: "anyone routes on preview", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `        !has(object.spec.entryPoints) || !('{{ .Values.cellDelivery.previewEntryPoint }}' in object.spec.entryPoints)`, To: `        true`}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "the cluster admin writes a preview twin"},
		{Name: "an IngressRoute may name an entry point beside the known ones", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `object.spec.entryPoints.all(e, e in`, To: `object.spec.entryPoints.exists(e, e in`}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "with a known and an unknown"},
		{Name: "an IngressRoute may name an empty list of entry points", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: `(has(object.spec.entryPoints) && size(object.spec.entryPoints) > 0 &&`, To: `(has(object.spec.entryPoints) &&`}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "with an empty list"},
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
		{Name: "a Certificate may write any Secret", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "(variables.resource != 'certificates' || object.spec.secretName in variables.secrets)", To: "(variables.resource != 'certificates' || true)"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes a copy of the Certificate naming the namespace's registry token"},
		{Name: "a route may serve any Secret", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "          object.spec.tls.secretName in variables.secrets)", To: "          true)"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes a copy of the IngressRoute naming another app's certificate"},
		{Name: "an ExternalName Service is admitted under any name", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "(object.metadata.name in ['interceptor', 'paused']) == (has(object.spec.type) && object.spec.type == 'ExternalName') &&", To: "(!(object.metadata.name in ['interceptor', 'paused']) || (has(object.spec.type) && object.spec.type == 'ExternalName')) &&"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes an ExternalName Service under another name"},
		{Name: "the interceptor Service may select pods", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "(object.metadata.name in ['interceptor', 'paused']) == (has(object.spec.type) && object.spec.type == 'ExternalName') &&", To: "(!(has(object.spec.type) && object.spec.type == 'ExternalName') || object.metadata.name in ['interceptor', 'paused']) &&"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes an interceptor Service that selects pods"},
		{Name: "the interceptor Service may name any host", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "(object.metadata.name == 'interceptor' ? 'keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local' :", To: "(object.metadata.name == 'interceptor' ? object.spec.externalName :"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes the interceptor Service naming a host outside the cell"},
		{Name: "the paused Service may name any host", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: ": 'loop-runtime-paused.loop-runtime-system.svc.cluster.local'))))", To: ": object.spec.externalName))))"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes the paused Service naming a host outside the cell"},
		{Name: "the paused Service is not admitted", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "(object.metadata.name in ['interceptor', 'paused']) == (has(object.spec.type)", To: "(object.metadata.name in ['interceptor']) == (has(object.spec.type)"}},
			CaughtBy: []string{"TestRenderedReleasesAreAdmittedAfterPreparation"},
			Cause:    "operator writes the paused Service:"},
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
		{Name: "anyone writes a registration", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "\"request.userInfo.username in ['{{ $registry }}', 'system:serviceaccount:kube-system:generic-garbage-collector', '{{ $operator }}']\"", To: "\"true\""}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterWritesTheRegistry"},
			Cause:    "a cluster admin creates a registration"},
		{Name: "the garbage collector cannot remove a finalizer from a registration", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "['{{ $registry }}', 'system:serviceaccount:kube-system:generic-garbage-collector', '{{ $operator }}']", To: "['{{ $registry }}', '{{ $operator }}']"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterWritesTheRegistry"},
			Cause:    "the garbage collector removes the registration's finalizer"},
		{Name: "the garbage collector changes a registration's spec", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "(request.operation == 'UPDATE' &&\n        object.spec == oldObject.spec &&", To: "(request.operation == 'UPDATE' &&\n        true &&"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterWritesTheRegistry"},
			Cause:    "the garbage collector removes the finalizer and raises the epoch"},
		{Name: "the garbage collector labels a registration", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "(request.operation == 'UPDATE' &&\n        object.spec == oldObject.spec &&\n        object.metadata.?labels.orValue({}) == oldObject.metadata.?labels.orValue({}) &&", To: "(request.operation == 'UPDATE' &&\n        object.spec == oldObject.spec &&\n        true &&"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterWritesTheRegistry"},
			Cause:    "the garbage collector removes the finalizer and labels the registration"},
		{Name: "the garbage collector annotates a registration", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "object.metadata.?annotations.orValue({}) == oldObject.metadata.?annotations.orValue({}) &&\n        object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]))", To: "true &&\n        object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]))"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterWritesTheRegistry"},
			Cause:    "the garbage collector removes the finalizer and annotates the registration"},
		{Name: "the garbage collector gives a registration an owner", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([]))", To: "true)"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterWritesTheRegistry"},
			Cause:    "the garbage collector removes the finalizer and gives the registration an owner"},
		{Name: "anyone creates a delivery namespace", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "\"request.operation != 'CREATE' || request.userInfo.username == '{{ $registry }}'\"", To: "\"true\""}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterCreatesADeliveryNamespace"},
			Cause:    "the ctrl-runtime identity creates the delivery namespace"},
		{Name: "a delivery namespace is created without the environment's label", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "variables.labels[?'runtime.getloopscale.com/environment'].orValue('').matches('^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')", To: "true"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterCreatesADeliveryNamespace"},
			Cause:    "the registry writer creates a delivery namespace without the environment's label"},
		{Name: "a delivery namespace is created with the delivery label not true", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "(variables.labels['{{ $label }}'] == 'true' &&", To: "(true &&"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterCreatesADeliveryNamespace"},
			Cause:    "the registry writer creates a namespace with the delivery label not"},
		{Name: "an update adds the delivery label, empty", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "(('{{ $label }}' in variables.oldLabels) == ('{{ $label }}' in variables.labels) &&", To: "(true &&"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterCreatesADeliveryNamespace"},
			Cause:    "adds the delivery label, empty, to the namespace created first"},
		{Name: "an update changes the delivery label", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "variables.oldLabels[?'{{ $label }}'].orValue('') == variables.labels[?'{{ $label }}'].orValue('') &&", To: "true &&"}},
			CaughtBy: []string{"TestADeliveryNamespaceKeepsItsLabels"},
			Cause:    "sets the delivery label to"},
		{Name: "an update changes the environment's label of a delivery namespace", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "variables.oldLabels[?'runtime.getloopscale.com/environment'].orValue('') == variables.labels[?'runtime.getloopscale.com/environment'].orValue(''))", To: "true)"}},
			CaughtBy: []string{"TestADeliveryNamespaceKeepsItsLabels"},
			Cause:    "changes the environment's label"},
		{Name: "an update that removes the delivery label is not matched", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "(request.operation == 'UPDATE' && has(oldObject.metadata.labels) && '{{ $label }}' in oldObject.metadata.labels)", To: "false"}},
			CaughtBy: []string{"TestADeliveryNamespaceKeepsItsLabels"},
			Cause:    "removes the delivery label"},
		{Name: "the status of a namespace is not matched", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "resources: [\"namespaces\", \"namespaces/status\", \"namespaces/finalize\"]", To: "resources: [\"namespaces\", \"namespaces/finalize\"]"}},
			CaughtBy: []string{"TestADeliveryNamespaceKeepsItsLabels"},
			Cause:    "takes the delivery label off through status"},
		{Name: "the finalizers of a namespace are not matched", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "resources: [\"namespaces\", \"namespaces/status\", \"namespaces/finalize\"]", To: "resources: [\"namespaces\", \"namespaces/status\"]"}},
			CaughtBy: []string{"TestADeliveryNamespaceKeepsItsLabels"},
			Cause:    "takes the delivery label off through finalize"},
		{Name: "the registry writer cannot create a namespace", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "resources: [\"namespaces\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\"]", To: "resources: [\"namespaces\"]\n    verbs: [\"get\", \"list\", \"watch\"]"}},
			CaughtBy: []string{"TestOnlyTheRegistryWriterCreatesADeliveryNamespace"},
			Cause:    "cannot create resource \"namespaces\""},
		{Name: "a delivery record is followed in a cell that delivers through GitOps", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "case block != nil && !operator:", To: "case false:"}},
			CaughtBy: []string{"TestDeliveryPathNeedsTheEntryAndTheCellToAgree"},
			Cause:    "a delivery record for a cell that delivers through GitOps"},
		{Name: "a cell that delivers by operator takes an environment without a record", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "case block == nil && operator:", To: "case false:"}},
			CaughtBy: []string{"TestDeliveryPathNeedsTheEntryAndTheCellToAgree"},
			// The delivery path then runs without a record and dereferences it.
			Cause: "invalid memory address or nil pointer dereference"},
		{Name: "a delivery record naming another cell is followed", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "case block != nil && block.CellID != cellID:", To: "case false:"}},
			CaughtBy: []string{"TestDeliveryPathNeedsTheEntryAndTheCellToAgree"},
			Cause:    "a delivery record naming another cell"},
		{Name: "a namespace without the delivery label is adopted", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "range []string{LabelDeliveryNamespace, constants.LabelEnvironment, constants.LabelTenant}", To: "range []string{constants.LabelEnvironment, constants.LabelTenant}"}},
			CaughtBy: []string{"TestTenantControllerNeverAdoptsATakenNamespace"},
			Cause:    "the name is taken"},
		{Name: "a delivery namespace of another environment is adopted", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "range []string{LabelDeliveryNamespace, constants.LabelEnvironment, constants.LabelTenant}", To: "range []string{LabelDeliveryNamespace, constants.LabelTenant}"}},
			CaughtBy: []string{"TestTenantControllerNeverAdoptsATakenNamespace"},
			Cause:    "the name is taken"},
		{Name: "a delivery namespace of another tenant is adopted", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "range []string{LabelDeliveryNamespace, constants.LabelEnvironment, constants.LabelTenant}", To: "range []string{LabelDeliveryNamespace, constants.LabelEnvironment}"}},
			CaughtBy: []string{"TestTenantControllerNeverAdoptsATakenNamespace"},
			Cause:    "the name is taken"},
		{Name: "a namespace created again is taken under the registration's pinned UID", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "if pinnedUID != \"\" && string(ns.UID) != pinnedUID {", To: "if false {"}},
			CaughtBy: []string{"TestTenantControllerNeverAdoptsATakenNamespace"},
			Cause:    "the namespace is another incarnation"},
		{Name: "a namespace found under another UID than the pinned one is adopted", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "if pinnedUID != \"\" && string(existing.UID) != pinnedUID {", To: "if false {"}},
			CaughtBy: []string{"TestTenantControllerNeverAdoptsATakenNamespace"},
			Cause:    "the other incarnation, found on the next reconcile"},
		{Name: "a record behind the registration takes it back", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "if spec.Epoch < reg.Spec.Epoch {", To: "if false {"}},
			CaughtBy: []string{"TestTenantControllerUpdatesTheRegistrationItReads"},
			Cause:    "the record is behind the registration"},
		{Name: "the update drops what the registry holds beyond the record", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "next := reg.DeepCopy()", To: "next := reg.DeepCopy()\n\tnext.Spec.Tombstone = nil"}},
			CaughtBy: []string{"TestTenantControllerUpdatesTheRegistrationItReads"},
			// loop-runtime-cell-registry-writes (vap-cell-registry.yaml) refuses every update that
			// removes a tombstone, so the dropped tombstone never reaches the registration.
			Cause: "ValidatingAdmissionPolicy 'loop-runtime-cell-registry-writes' with binding 'loop-runtime-cell-registry-writes' denied request: A registration keeps its tombstone, and no write lowers its key."},
		{Name: "the update drops the restore generation the registry holds", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "next := reg.DeepCopy()", To: "next := reg.DeepCopy()\n\tnext.Spec.RestoreGeneration = 0"}},
			CaughtBy: []string{"TestTenantControllerUpdatesTheRegistrationItReads"},
			AnyCause: []string{"this write takes it from 4 to 1 (absent)", "want the one recorded, 4"}},
		{Name: "the delivery namespace is not opted into image signature checks", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "constants.LabelImageSignatureInclude: \"true\",", To: ""}},
			CaughtBy: []string{"TestTenantControllerCreatesTheDeliveryNamespaceAndRegistersIt"},
			Cause:    "is created with the delivery label set to"},
		{Name: "the delivery namespace carries the project in the environment's label", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "constants.LabelEnvironment:           block.Identity.EnvironmentUID,", To: "constants.LabelEnvironment:           block.Identity.ProjectID,"}},
			CaughtBy: []string{"TestTenantControllerCreatesTheDeliveryNamespaceAndRegistersIt"},
			Cause:    "is created with the delivery label set to"},
		{Name: "the delivery namespace is registered before its NetworkPolicies exist", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "if err := tenantpolicy.ApplyTenantNetworkPolicies(ctx, w, nsName, r.ingressNS(), \"networkpolicy\", constants.ManagedByEnvironmentController, r.Egress); err != nil {", To: "if _, err := tenantpolicy.ParseEgressPolicy(\"\", \"\"); err != nil {"}},
			CaughtBy: []string{"TestTenantControllerCreatesTheDeliveryNamespaceAndRegistersIt"},
			Cause:    "in the delivery namespace: networkpolicies.networking.k8s.io"},
		{Name: "a delivery namespace's environment label need not be a UID", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: ".orValue('').matches('^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$') &&", To: ".orValue('') != '' &&"}},
			CaughtBy: []string{"TestADeliveryNamespaceIsCreatedWithTheEnvironmentUIDTheTenantAndTheSignatureOptIn"},
			Cause:    "the environment's label is its name"},
		{Name: "a delivery namespace may be created without its tenant", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "variables.labels[?'runtime.getloopscale.com/tenant'].orValue('') != '' &&", To: "true &&"}},
			CaughtBy: []string{"TestADeliveryNamespaceIsCreatedWithTheEnvironmentUIDTheTenantAndTheSignatureOptIn"},
			Cause:    "no tenant"},
		{Name: "a delivery namespace may be created outside image signature checks", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "variables.labels[?'policy.sigstore.dev/include'].orValue('') == 'true')", To: "true)"}},
			CaughtBy: []string{"TestADeliveryNamespaceIsCreatedWithTheEnvironmentUIDTheTenantAndTheSignatureOptIn"},
			Cause:    "no image signature opt-in"},
		{Name: "the registry writer writes NetworkPolicies in any namespace", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "\"namespaceObject.metadata.?labels.orValue({})[?'{{ $label }}'].orValue('') == 'true'\"\n      message: \"The registry writer writes NetworkPolicies", To: "\"true\"\n      message: \"The registry writer writes NetworkPolicies"}},
			CaughtBy: []string{"TestTheRegistryWriterWritesOnlyTheTenantNetworkPolicies"},
			Cause:    "outside a delivery namespace"},
		{Name: "the registry writer writes any NetworkPolicy", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "\"object.metadata.name in ['deny-all', 'allow-ingress-traefik', 'allow-egress']\"", To: "\"true\""}},
			CaughtBy: []string{"TestTheRegistryWriterWritesOnlyTheTenantNetworkPolicies"},
			Cause:    "creates another NetworkPolicy in a delivery namespace"},
		{Name: "the registry writer cannot write NetworkPolicies", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "resources: [\"networkpolicies\"]\n    verbs: [\"get\", \"list\", \"watch\", \"create\", \"update\", \"patch\"]", To: "resources: [\"networkpolicies\"]\n    verbs: [\"get\", \"list\", \"watch\"]"}},
			CaughtBy: []string{"TestTheRegistryWriterWritesOnlyTheTenantNetworkPolicies", "TestTenantControllerCreatesTheDeliveryNamespaceAndRegistersIt"},
			Cause:    "cannot create resource \"networkpolicies\""},
		{Name: "anyone creates a namespace marked for cleanup", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "request.operation == 'CREATE' ? request.userInfo.username == '{{ $operator }}' :", To: "request.operation == 'CREATE' ? true :"}},
			CaughtBy: []string{"TestOperatorCreatesAndDeletesOnlyNamespacesMarkedForCleanup"},
			Cause:    "the admin creates a namespace marked for cleanup"},
		{Name: "the operator deletes a delivery namespace without a tombstone", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "        (has(params.spec.tombstone) && params.spec.tombstone.deletedUpToEpoch >= params.spec.epoch)\n", To: "        true\n"}},
			CaughtBy: []string{"TestOperatorDeletesADeliveryNamespaceOnlyUnderATombstoneCoveringItsEpoch", "TestOperatorCreatesAndDeletesOnlyNamespacesMarkedForCleanup"},
			Cause:    "did not refuse its probe"},
		{Name: "a tombstone below the registration's epoch lets the operator delete", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "params.spec.tombstone.deletedUpToEpoch >= params.spec.epoch)", To: "params.spec.tombstone.deletedUpToEpoch >= 1)"}},
			CaughtBy: []string{"TestOperatorDeletesADeliveryNamespaceOnlyUnderATombstoneCoveringItsEpoch"},
			Cause:    "a tombstone below the registration's epoch did not refuse its probe"},
		{Name: "another environment's tombstone lets the operator delete", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "        params.spec.identity.environmentUID != oldObject.metadata.labels[?'runtime.getloopscale.com/environment'].orValue('') ||\n", To: "        params.spec.identity.environmentUID == oldObject.metadata.labels[?'runtime.getloopscale.com/environment'].orValue('') ||\n"}},
			CaughtBy: []string{"TestOperatorDeletesADeliveryNamespaceOnlyUnderATombstoneCoveringItsEpoch"}},
		{Name: "a cell with no registration refuses every DELETE of a namespace", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "parameterNotFoundAction: Allow", To: "parameterNotFoundAction: Deny"}},
			CaughtBy: []string{"TestTheNamespaceControllerStillDeletesADeliveryNamespace"},
			Cause:    "no params found for policy binding"},
		{Name: "the agent cannot read the barrier records", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "  name: loop-runtime-delivery-agent-retirement\n  namespace: loop-runtime-system\nrules:\n  - apiGroups: [\"\"]\n    resources: [\"configmaps\"]\n    verbs: [\"get\"]", To: "  name: loop-runtime-delivery-agent-retirement\n  namespace: loop-runtime-system\nrules:\n  - apiGroups: [\"\"]\n    resources: [\"configmaps\"]\n    verbs: [\"list\"]"}},
			CaughtBy: []string{"TestOperatorOpensHoldsAndClosesTheRecordOfARetirement"},
			Cause:    "the agent reads the record"},
		{Name: "the delivery namespace is registered without the ServiceAccount its pods run as", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "if err := ensureAppServiceAccount(ctx, w, nsName, block.ExecutionProfile.ServiceAccountName); err != nil {", To: "if err := error(nil); err != nil {"}},
			CaughtBy: []string{"TestTheTenantControllerCreatesTheServiceAccountThePodsRunAs"},
			Cause:    "serviceaccounts \"loop-runtime-app\" not found"},
		{Name: "the tenant controller accepts any ServiceAccount under the profile's name", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "if existing.AutomountServiceAccountToken == nil || *existing.AutomountServiceAccountToken ||", To: "if existing.AutomountServiceAccountToken != nil && false ||"}},
			CaughtBy: []string{"TestTheTenantControllerRegistersNoEnvironmentOverAServiceAccountThatMountsAToken"},
			Cause:    "want it refused"},
		{Name: "the registry writer writes ServiceAccounts in any namespace", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "\"namespaceObject.metadata.?labels.orValue({})[?'{{ $label }}'].orValue('') == 'true'\"\n      message: \"The registry writer writes ServiceAccounts", To: "\"true\"\n      message: \"The registry writer writes ServiceAccounts"}},
			CaughtBy: []string{"TestTheRegistryWriterWritesOnlyTheAppServiceAccount"},
			Cause:    "creates outside a delivery namespace"},
		{Name: "the registry writer writes any ServiceAccount", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "\"object.metadata.name == '{{ $appSA }}'\"", To: "\"true\""}},
			CaughtBy: []string{"TestTheRegistryWriterWritesOnlyTheAppServiceAccount"},
			Cause:    "creates another ServiceAccount"},
		{Name: "the app ServiceAccount may mount a token", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "\"has(object.automountServiceAccountToken) && object.automountServiceAccountToken == false\"", To: "\"true\""}},
			CaughtBy: []string{"TestTheRegistryWriterWritesOnlyTheAppServiceAccount"},
			Cause:    "creates a ServiceAccount that mounts a token"},
		{Name: "the app ServiceAccount may hold Secrets", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "\"size(object.?secrets.orValue([])) == 0 && size(object.?imagePullSecrets.orValue([])) == 0\"", To: "\"true\""}},
			CaughtBy: []string{"TestTheRegistryWriterWritesOnlyTheAppServiceAccount"},
			Cause:    "creates a ServiceAccount that holds a Secret"},
		{Name: "the registry writer cannot create the app ServiceAccount", Edits: []mutationtest.Edit{
			{File: deliveryRBACTemplate, From: "resources: [\"serviceaccounts\"]\n    verbs: [\"get\", \"create\"]", To: "resources: [\"serviceaccounts\"]\n    verbs: [\"get\"]"}},
			CaughtBy: []string{"TestTheRegistryWriterWritesOnlyTheAppServiceAccount", "TestTheTenantControllerCreatesTheServiceAccountThePodsRunAs"},
			Cause:    "cannot create resource \"serviceaccounts\""},
		{Name: "the release policy reads a deleted release's metadata", Edits: []mutationtest.Edit{
			{File: releasePolicyTemplate, From: "        request.operation == 'DELETE' ? 0 :\n", To: ""},
			{File: releasePolicyTemplate, From: "    - name: metadataChanged\n      expression: >-\n        request.operation == 'CREATE' ||", To: "    - name: metadataChanged\n      expression: >-\n        true ||"}},
			CaughtBy: []string{"TestPoliciesThatReadObjectAdmitADelete"},
			Cause:    "composited variable \"metadataBytes\" fails to evaluate"},
		{Name: "the CRD forward-only policy matches a delete", Edits: []mutationtest.Edit{
			{File: crdForwardTemplate, From: `operations: ["CREATE", "UPDATE"]`, To: `operations: ["CREATE", "UPDATE", "DELETE"]`}},
			CaughtBy: []string{"TestPoliciesThatReadObjectAdmitADelete"},
			Cause:    "no such key: spec"},
		{Name: "the tenant controller provisions under a tombstone that covers the record", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "if current != nil && current.Spec.Tombstone.Covers(block.PlacementEpoch) {", To: "if false {"}},
			CaughtBy: []string{"TestADeletionTombstonesACellThatNeverHadTheEnvironment"},
			Cause:    "a stale record under the tombstone"},
		{Name: "a cell that never had the environment gets no tombstone", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "\tif reg == nil {\n\t\treg = &loopruntimev1.EnvironmentRegistration{", To: "\tif reg == nil {\n\t\treturn nil\n\t\treg = &loopruntimev1.EnvironmentRegistration{"}},
			CaughtBy: []string{"TestADeletionTombstonesACellThatNeverHadTheEnvironment"},
			Cause:    "the registration:"},
		{Name: "an older deletion marker lowers the tombstone", Edits: []mutationtest.Edit{
			{File: deliveryController, From: "if !reg.Spec.Tombstone.Below(tomb.DeletedUpToEpoch, tomb.DeletedAtRevision) {\n\t\treturn nil\n\t}", To: ""}},
			CaughtBy: []string{"TestADeletionTombstonesTheRegistrationTheCellHolds"},
			Cause:    "keeps its tombstone"},
		{Name: "a delivery namespace is created under its registration's tombstone", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "!has(params.spec.tombstone) || params.spec.tombstone.deletedUpToEpoch < params.spec.epoch", To: "true"}},
			CaughtBy: []string{"TestADeletionTombstonesACellThatNeverHadTheEnvironment"},
			Cause:    "want a refusal by loop-runtime-delivery-namespace-tombstone"},
		{Name: "the registry writer lowers or removes a tombstone", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "        request.operation != 'UPDATE' || request.kind.kind != 'EnvironmentRegistration' ||\n        !has(oldObject.spec.tombstone) ||", To: "        true ||"}},
			CaughtBy: []string{"TestADeletionTombstonesTheRegistrationTheCellHolds"},
			Cause:    "keeps its tombstone"},
		{Name: "the registry writer lowers a tombstone's revision", Edits: []mutationtest.Edit{
			{File: registryTemplate, From: "object.spec.tombstone.?deletedAtRevision.orValue(0) >= oldObject.spec.tombstone.?deletedAtRevision.orValue(0)", To: "true"}},
			CaughtBy: []string{"TestADeletionTombstonesTheRegistrationTheCellHolds"},
			Cause:    "lowers the tombstone's revision"},
	})
}
