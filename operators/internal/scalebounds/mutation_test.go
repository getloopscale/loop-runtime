// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it, and what they must say (see package mutationtest). The first
// one is the code before the guard: the resourceVersion alone does not keep a pause.
var mutants = []mutationtest.Mutant{
	{Name: "the guard admits every change of replicas", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif after < b.Min || after > b.Max {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestLateAutoscalerWriteCannotLeaveThePause", "TestCertificationEndsAWriteAdmittedBeforeThePause", "TestPausedReplicasChangeOnlyToThePausedCount",
			"TestReplicasStayWithinTheScaledObjectBounds", "TestOperatorWriteOutsideTheBoundsIsRefused", "TestLateHPAWriteAfterModeChangeKeepsCapacity"},
		Cause: "want the guard's refusal"},
	{Name: "the guard ignores the scale subresource", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `if req.SubResource != "" && req.SubResource != "scale" {`, To: `if req.SubResource != "" {`}},
		CaughtBy: []string{"TestLateAutoscalerWriteCannotLeaveThePause", "TestPausedReplicasChangeOnlyToThePausedCount"},
		Cause:    "want the guard's refusal"},
	{Name: "the guard ignores writes of the deployment itself", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `if req.SubResource != "" && req.SubResource != "scale" {`, To: `if req.SubResource != "scale" {`}},
		CaughtBy: []string{"TestPausedReplicasChangeOnlyToThePausedCount"},
		Cause:    "an update of the deployment: want the guard's refusal"},
	{Name: "the guard is not registered for the scale subresource", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `Resources: []string{"deployments", "deployments/scale"}, Scope: &namespaced},`, To: `Resources: []string{"deployments"}, Scope: &namespaced},`}},
		CaughtBy: []string{"TestPausedReplicasChangeOnlyToThePausedCount"},
		Cause:    "want the guard's refusal"},
	{Name: "the guard is not registered for the deployment", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `Resources: []string{"deployments", "deployments/scale"}, Scope: &namespaced},`, To: `Resources: []string{"deployments/scale"}, Scope: &namespaced},`}},
		CaughtBy: []string{"TestPausedReplicasChangeOnlyToThePausedCount"},
		Cause:    "an update of the deployment: want the guard's refusal"},
	{Name: "the guard fails open when it cannot read the ScaledObject", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tso, err := ScaledObjectOf(ctx, a.Reader, req.Namespace, name)\n\tif err != nil {\n\t\treturn deny(", To: "\tso, err := ScaledObjectOf(ctx, a.Reader, req.Namespace, name)\n\tif err != nil {\n\t\treturn allow\n\t\treturn deny("}},
		CaughtBy: []string{"TestFailedReadOfTheScaledObjectRefusesTheChange"},
		Cause:    "admitted although the ScaledObject could not be read"},
	{Name: "the guard fails open on unreadable bounds", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tb, ok, err := BoundsOf(so)\n\tif err != nil {\n\t\treturn deny(", To: "\tb, ok, err := BoundsOf(so)\n\tif err != nil {\n\t\treturn allow\n\t\treturn deny("}},
		CaughtBy: []string{"TestUnreadablePausedCountRefusesTheChange", "TestUnreadableBoundRefusesTheChange"},
		Cause:    "refus"},
	{Name: "the certification does not write the deployment", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "id, err := w.Update(ctx, dep)", To: "id, err := \"\", error(nil)"},
		{File: "pause.go", From: `if dep.UID != uid || dep.ResourceVersion == "" || dep.ResourceVersion == read {`, To: "if dep.UID != uid {"},
		{File: "pause.go", From: "if err := w.HandBack(ctx, ref, FenceManager,", To: "if err := func(...any) error { return nil }(ctx, ref, FenceManager,"}},
		CaughtBy: []string{"TestCertificationEndsAWriteAdmittedBeforeThePause"},
		Cause:    "replicas, want 0"},
	{Name: "the certification does not wait for KEDA's Paused condition", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "} else if !ok {", To: "} else if !ok && false {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "before KEDA reports the pause"},
	{Name: "the certification does not check the registration", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := Installed(ctx, p.Reader, p.Registration, p.Guard); err != nil {\n\t\treturn err\n", To: "if err := Installed(ctx, p.Reader, p.Registration, p.Guard); err != nil && false {\n\t\treturn err\n"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration absent"},
	{Name: "the certification accepts a registration that fails open", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if got.FailurePolicy == nil || *got.FailurePolicy != admissionregistrationv1.Fail {", To: "if got.FailurePolicy == nil {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalebounds-test-fails-open"},
	{Name: "the certification accepts a registration of other namespaces", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if !equality.Semantic.DeepEqual(got.Rules, w.Rules) || !equality.Semantic.DeepEqual(got.NamespaceSelector, w.NamespaceSelector) {", To: "if !equality.Semantic.DeepEqual(got.Rules, w.Rules) {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalebounds-test-other-ns"},
	{Name: "the certification accepts a registration of other operations", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if !equality.Semantic.DeepEqual(got.Rules, w.Rules) || !equality.Semantic.DeepEqual(got.NamespaceSelector, w.NamespaceSelector) {", To: "if !equality.Semantic.DeepEqual(got.NamespaceSelector, w.NamespaceSelector) {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalebounds-test-update-only"},
	{Name: "the certification accepts a registration with conditions", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if !sameConditions(got.MatchConditions, w.MatchConditions) ||", To: "if false ||"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalebounds-test-conditioned"},
	{Name: "the certification accepts other conditions of the same number", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\t\tif got[i] != want[i] {", To: "\t\tif got[i] != want[i] && false {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalebounds-test-chain-conditioned"},
	{Name: "the certification accepts a registration that sends elsewhere", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if !equality.Semantic.DeepEqual(got.ClientConfig.URL, w.ClientConfig.URL) ||", To: "if false ||"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalebounds-test-elsewhere"},
	{Name: "the certification does not probe the guard in the namespace", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := p.guarded(ctx, dep, certified, capacity, probe); err != nil {", To: "if err := p.guarded(ctx, dep, certified, capacity, probe); err != nil && false {"}},
		CaughtBy: []string{"TestCertificationNeedsTheGuardInTheNamespace", "TestFloorCertificationNeedsTheGuard"},
		Cause:    "want its error, got <nil>"},
	{Name: "the certification accepts a write that did not move the resourceVersion", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `if dep.UID != uid || dep.ResourceVersion == "" || dep.ResourceVersion == read {`, To: "if dep.UID != uid {"}},
		CaughtBy: []string{"TestCertificationNeedsItsWriteToMoveTheResourceVersion"},
		Cause:    "want the error, got <nil>"},
	{Name: "the pause takes a ScaledObject of another target", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `		return fmt.Errorf("scalebounds: ScaledObject %s/%s does not target deployment %s", so.GetNamespace(), so.GetName(), target)`, To: "\t\treturn nil"}},
		CaughtBy: []string{"TestScaledObjectOfAnotherTargetIsRefused"},
		Cause:    "through the ScaledObject of a Rollout"},
	{Name: "the pause takes a ScaledObject of a Rollout of the same name", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `(ref["kind"] != "" && ref["kind"] != "Deployment") ||`, To: "false ||"}},
		CaughtBy: []string{"TestScaledObjectOfAnotherTargetIsRefused"},
		Cause:    "AtCreate accepted a ScaledObject that targets a Rollout"},
	{Name: "CreateRoot creates a root over an existing ScaledObject", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif existing != nil {\n", To: "\tif existing != nil && false {\n"}},
		CaughtBy: []string{"TestRootIsNotCreatedOverAnExistingScaledObject"},
		Cause:    "the Deployment was created over an existing ScaledObject"},
	{Name: "CreateRoot trusts the pause it sent", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "paused && (err != nil || !ok || count != 0) {", To: "paused && (err != nil || !ok || count != 0) && false {"}},
		CaughtBy: []string{"TestCreateRootRequiresTheStoredPause"},
		Cause:    "CreateRoot succeeded although the stored ScaledObject is not paused"},
	{Name: "the guard lets the replicas change before the ScaledObject", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\t\tif moves {\n", To: "\t\tif false {\n"}},
		CaughtBy: []string{"TestReplicasDoNotChangeBeforeTheScaledObject"},
		Cause:    "before the ScaledObject: want the guard's refusal"},
	{Name: "the guard lets a paused Deployment be deleted", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif req.Operation == admissionv1.Delete || completesDeletion(req) {\n", To: "\tif completesDeletion(req) {\n"}},
		CaughtBy: []string{"TestCertificationEndsACreateAdmittedBeforeThePause"},
		Cause:    "the deletion of the paused Deployment: want the guard's refusal"},
	{Name: "the guard is not registered for DELETE", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete},", To: "admissionregistrationv1.Create, admissionregistrationv1.Update},"}},
		CaughtBy: []string{"TestCertificationEndsACreateAdmittedBeforeThePause"},
		Cause:    "the deletion of the paused Deployment: want the guard's refusal"},
	{Name: "the guard reads the pause of the name a CREATE was sent under", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\t\tif stored := objectName(req.Object.Raw); stored != \"\" {", To: "\t\tif stored := objectName(req.Object.Raw); stored != \"\" && false {"}},
		CaughtBy: []string{"TestCreateChecksTheStoredName"},
		Cause:    "was admitted under web's pause"},
	{Name: "the probe takes any refusal that names the guard", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `strings.HasPrefix(status.Status().Message, fmt.Sprintf("admission webhook %q denied the request", WebhookName))`, To: `strings.Contains(err.Error(), WebhookName)`}},
		CaughtBy: []string{"TestCertificationRejectsAnotherWebhooksDenial"},
		Cause:    "certified where only another webhook refuses"},
	{Name: "the probe runs on a scale that moved", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif !capacity(scale.Spec.Replicas) {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestScaleThatMovedBeforeTheProbeIsNotYet"},
		Cause:    "want NotCertifiedError"},
	{Name: "the certification checks the replicas neither before the probe nor after its write", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif !capacity(scale.Spec.Replicas) {\n", To: "\tif false {\n"},
		{File: "pause.go", From: "\tif dep.Spec.Replicas == nil || !capacity(*dep.Spec.Replicas) {\n", To: "\tif dep.Spec.Replicas == nil {\n"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "want NotCertifiedError"},
	{Name: "the registration's Service port is compared as given", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif ref == nil || ref.Port != nil {\n", To: "\tif true {\n"}},
		CaughtBy: []string{"TestInstalledAcceptsTheDefaultServicePort"},
		Cause:    "the defaulted port is not the same address"},
	{Name: "the pause takes a ScaledObject of another API version", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `(ref["apiVersion"] != "" && ref["apiVersion"] != "apps/v1")`, To: "false"}},
		CaughtBy: []string{"TestScaledObjectOfAnotherTargetIsRefused"},
		Cause:    "targets another API version"},
	{Name: "the guard admits a Deployment created under a pause", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tcase admissionv1.Create:\n", To: "\tcase admissionv1.Create:\n\t\treturn allow\n"}},
		CaughtBy: []string{"TestDeploymentCreatedUnderAPauseStartsAtThePausedCount"},
		Cause:    "want the guard's refusal"},
	{Name: "the guard is not registered for CREATE", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete},", To: "Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update, admissionregistrationv1.Delete},"}},
		CaughtBy: []string{"TestDeploymentCreatedUnderAPauseStartsAtThePausedCount"},
		Cause:    "want the guard's refusal"},
	{Name: "a 404 from the listing of ScaledObjects reads as no pause", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif err != nil {\n\t\treturn nil, fmt.Errorf(\"list ScaledObject", To: "\tif err != nil {\n\t\treturn nil, nil\n\t}\n\tif err != nil {\n\t\treturn nil, fmt.Errorf(\"list ScaledObject"}},
		CaughtBy: []string{"TestUnservedScaledObjectRefusesTheChange"},
		Cause:    "was admitted on a 404"},
	{Name: "a root created during the pause starts at its declared replicas", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tdep.Spec.Replicas = &zero\n", To: "\t_ = zero\n"}},
		CaughtBy: []string{"TestRootCreatedDuringThePauseStartsPaused"},
		Cause:    "was stored above the paused count"},
	{Name: "a root created during the pause starts with its ScaledObject running", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tannotations[PausedReplicasAnnotation] = \"0\"\n\tso.SetAnnotations(annotations)\n\treturn nil\n}", To: "\tso.SetAnnotations(annotations)\n\treturn nil\n}"},
		{File: "pause.go", From: "paused && (err != nil || !ok || count != 0) {", To: "paused && (err != nil || !ok || count != 0) && false {"}},
		CaughtBy: []string{"TestRootCreatedDuringThePauseStartsPaused"},
		Cause:    "paused: the ScaledObject was created with paused-replicas"},
	{Name: "AtCreate takes the ScaledObject of another deployment", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "so.GetName() != ScaledObjectName(dep.Name) ||", To: "false ||"}},
		CaughtBy: []string{"TestRootCreatedDuringThePauseStartsPaused"},
		Cause:    "accepted the ScaledObject of another deployment"},
	{Name: "the probe takes a refusal that quotes the guard's", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `strings.HasPrefix(status.Status().Message, fmt.Sprintf("admission webhook %q denied the request", WebhookName))`, To: `strings.Contains(status.Status().Message, fmt.Sprintf("admission webhook %q denied the request", WebhookName))`}},
		CaughtBy: []string{"TestCertificationRejectsADenialQuotingTheGuard"},
		Cause:    "quoting the guard's refusal"},
	{Name: "the guard reads the name of a deletion from the request only", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\t\tif name = objectName(req.OldObject.Raw); name == \"\" {\n\t\t\treturn deny(\"the deletion of a deployment in %s names no object\", req.Namespace)\n\t\t}\n", To: ""}},
		CaughtBy: []string{"TestDeleteCollectionCannotReopenACertifiedPause"},
		Cause:    "the deletion of every Deployment: want the guard's refusal"},
	{Name: "the guard lets the last finalizer go during the pause", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\treturn old.Metadata.DeletionTimestamp != nil && len(obj.Metadata.Finalizers) == 0\n", To: "\treturn false\n"}},
		CaughtBy: []string{"TestFinalizerRemovalWaitsForTheScaledObject"},
		Cause:    "the removal of the last finalizer of a Deployment under its ScaledObject: want the guard's refusal"},
	{Name: "a ScaledObject being deleted still bounds the replicas", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif so.GetDeletionTimestamp() != nil {\n\t\treturn Bounds{}, false, nil\n", To: "\tif false {\n\t\treturn Bounds{}, false, nil\n"}},
		CaughtBy: []string{"TestScaledObjectBeingDeletedBoundsNothing"},
		Cause:    "KEDA's restore of the original count"},
	{Name: "the pause of a ScaledObject being deleted is certified", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif !found || so.GetDeletionTimestamp() != nil {\n", To: "\tif !found {\n"}},
		CaughtBy: []string{"TestCertificationRefusesAScaledObjectBeingDeleted"},
		Cause:    "the pause of a ScaledObject being deleted was certified"},
	{Name: "the listing of a ScaledObject takes an empty namespace", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif namespace == \"\" {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestEmptyNamespaceIsRefused"},
		Cause:    "Pause with an empty namespace"},
	{Name: "CreateRoot trusts the replicas it sent", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif paused && (dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0) {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestCreateRootRequiresTheStoredReplicas"},
		Cause:    "the stored Deployment is above the paused count"},
	{Name: "CreateRoot takes a replaced Deployment", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif stored.UID != dep.UID {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestCreateRootRequiresItsOwnDeployment"},
		Cause:    "the Deployment was replaced before its ScaledObject"},
	// The bounds guard: one rule for every writer, within the bounds of the ScaledObject.
	{Name: "the guard keeps only the pause", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif after < b.Min || after > b.Max {\n", To: "\tif b.Paused && (after < b.Min || after > b.Max) {\n"}},
		CaughtBy: []string{"TestReplicasStayWithinTheScaledObjectBounds", "TestOperatorWriteOutsideTheBoundsIsRefused", "TestLateHPAWriteAfterModeChangeKeepsCapacity"},
		Cause:    "want the guard's refusal"},
	{Name: "the guard exempts the operator", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tallow := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}\n", To: "\tallow := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}\n\tif req.UserInfo.Username == \"loop-runtime-operator\" {\n\t\treturn allow\n\t}\n"}},
		CaughtBy: []string{"TestOperatorWriteOutsideTheBoundsIsRefused"},
		Cause:    "the operator's write outside the bounds"},
	{Name: "the bounds leave out the idle count", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "} else if found && idle < b.Min {", To: "} else if found && idle < b.Min && false {"}},
		CaughtBy: []string{"TestBoundsAdmitEveryCountKEDAWrites"},
		Cause:    "KEDA's write of 1"},
	{Name: "the bounds leave out the fallback count", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "} else if found && fallback != 0 {", To: "} else if found && fallback != 0 && false {"}},
		CaughtBy: []string{"TestBoundsAdmitEveryCountKEDAWrites"},
		Cause:    "KEDA's write of 6"},
	{Name: "the bounds leave out KEDA's default maximum", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\t\tmaximum = kedaDefaultMax\n", To: "\t\tmaximum = 3\n"}},
		CaughtBy: []string{"TestBoundsAdmitEveryCountKEDAWrites"},
		Cause:    "KEDA's write of 100"},
	{Name: "the floor is certified below the capacity", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "func(n int32) bool { return n >= floor }", To: "func(n int32) bool { return true }"}},
		CaughtBy: []string{"TestFloorRisesOnlyAfterCapacity"},
		Cause:    "the floor of 2 was certified at 1 replica"},
	{Name: "the floor is certified without the conditional write", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := p.fence(ctx, dep, \"floor\",", To: "if err := func(...any) error { return nil }(ctx, dep, \"floor\","}},
		CaughtBy: []string{"TestLateHPAWriteAfterModeChangeKeepsCapacity"},
		Cause:    "should conflict on its resourceVersion"},
	{Name: "the certifying write stores an annotation", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif dep.Labels == nil {\n\t\tdep.Labels = map[string]string{}\n\t}\n\tdep.Labels[label] = value\n", To: "\tif dep.Annotations == nil {\n\t\tdep.Annotations = map[string]string{}\n\t}\n\tdep.Annotations[label] = value\n"}},
		CaughtBy: []string{"TestTheCertifyingWritesLeaveTheGenerationOfTheDeployment"},
		Cause:    "certifying write moved the generation"},
	{Name: "the certifying write is handed to the manager of the objects", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "w.HandBack(ctx, ref, FenceManager,", To: "w.HandBack(ctx, ref, \"loop-cell-operator-objects\","}},
		CaughtBy: []string{"TestTheFenceLabelOutlivesTheNextApplyOfTheObjects"},
		Cause:    "want loop-cell-operator-scale-fence Apply"},
	{Name: "the certifying write is not handed back", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := w.HandBack(ctx, ref, FenceManager,", To: "if err := func(...any) error { return nil }(ctx, ref, FenceManager,"}},
		CaughtBy: []string{"TestTheFenceLabelOutlivesTheNextApplyOfTheObjects"},
		Cause:    "of an attempt on the deployment"},
	{Name: "the floor is certified under a pause", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif b.Paused {\n\t\treturn 0, notYet(", To: "\tif false {\n\t\treturn 0, notYet("}},
		CaughtBy: []string{"TestFloorOfAPausedOrZeroMinimumIsNotCertified"},
		Cause:    "a floor was certified under a pause"},
	{Name: "the guard lets a Deployment under a running ScaledObject be deleted", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif req.Operation == admissionv1.Delete || completesDeletion(req) {\n", To: "\tif (req.Operation == admissionv1.Delete || completesDeletion(req)) && b.Paused {\n"}},
		CaughtBy: []string{"TestDeploymentUnderAScaledObjectIsDeletedAfterIt"},
		Cause:    "a ScaledObject with a minimum of zero: want the guard's refusal"},
	{Name: "the guard refuses an update without a ScaledObject that changes no replicas", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\t\tif moves {\n", To: "\t\tif req.Operation == admissionv1.Update {\n"}},
		CaughtBy: []string{"TestDeletionCompletesOnceTheScaledObjectIsGone"},
		Cause:    "the removal of the last finalizer of a Deployment without a ScaledObject"},
	{Name: "the certification trusts the replicas it read over the ones its write stored", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif dep.Spec.Replicas == nil || !capacity(*dep.Spec.Replicas) {\n", To: "\tif dep.Spec.Replicas == nil {\n"}},
		CaughtBy: []string{"TestFloorIsNotCertifiedWhenItsWriteLandsBelowIt"},
		Cause:    "certified with"},
	{Name: "the floor is certified for a ScaledObject that changed", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := p.unchanged(ctx, so, target, \"floor\"); err != nil {", To: "if err := p.unchanged(ctx, so, target, \"floor\"); err != nil && false {"}},
		CaughtBy: []string{"TestFloorIsNotCertifiedForAConfigurationThatChanged"},
		Cause:    "certified for a configuration that changed"},
	{Name: "the pause is certified for a ScaledObject that changed", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "return p.unchanged(ctx, so, target, \"pause\")", To: "return nil"}},
		CaughtBy: []string{"TestPauseIsNotCertifiedForAConfigurationThatChanged"},
		Cause:    "a pause was certified for a configuration that changed"},
	{Name: "the floor is certified for a Deployment being deleted", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif dep.DeletionTimestamp != nil {\n\t\treturn 0, notYet(", To: "\tif false {\n\t\treturn 0, notYet("}},
		CaughtBy: []string{"TestCertificationRefusesADeploymentBeingDeleted"},
		Cause:    "a floor was certified for a Deployment being deleted"},
	{Name: "the pause is certified for a Deployment being deleted", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif dep.DeletionTimestamp != nil {\n\t\treturn notYet(", To: "\tif false {\n\t\treturn notYet("}},
		CaughtBy: []string{"TestCertificationRefusesADeploymentBeingDeleted"},
		Cause:    "a pause was certified for a Deployment being deleted"},
	{Name: "the floor is certified without the registration", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := Installed(ctx, p.Reader, p.Registration, p.Guard); err != nil {\n\t\treturn 0, err\n", To: "if err := Installed(ctx, p.Reader, p.Registration, p.Guard); err != nil && false {\n\t\treturn 0, err\n"}},
		CaughtBy: []string{"TestFloorCertificationNeedsTheGuard"},
		Cause:    "floor certified with registration absent"},
	{Name: "a second ScaledObject scales the workload", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "\t\tif name != ScaledObjectName(target.Name) {\n", To: "\t\tif false {\n"}},
		CaughtBy: []string{"TestScaleModeChangesKeepOneControlChain", "TestAutoscalerTargetCannotBeRedirected"},
		Cause:    "want the chain's refusal"},
	{Name: "the chain targets any kind", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "\tif !target.deployment() {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestAutoscalerTargetCannotBeRedirected"},
		Cause:    "Rollout"},
	{Name: "an HPA of its own scales the workload", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "\tif name != HPAName(target.Name) {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestScaleModeChangesKeepOneControlChain"},
		Cause:    "a second HPA controlled by the canonical ScaledObject"},
	{Name: "an HPA under the derived name needs no controller", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "\tfor _, o := range obj.Metadata.OwnerReferences {\n", To: "\tif true {\n\t\treturn \"\"\n\t}\n\tfor _, o := range obj.Metadata.OwnerReferences {\n"}},
		CaughtBy: []string{"TestScaleModeChangesKeepOneControlChain"},
		Cause:    "an HPA under the derived name that no ScaledObject controls"},
	{Name: "a ScaledObject names its HPA", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "a.HorizontalPodAutoscalerConfig.Name != \"\" {", To: "a.HorizontalPodAutoscalerConfig.Name != \"\" && false {"}},
		CaughtBy: []string{"TestScaleModeChangesKeepOneControlChain"},
		Cause:    "a ScaledObject that names its HPA"},
	{Name: "an HPA may be controlled by the ScaledObject of another workload", Edits: []mutationtest.Edit{
		{File: "chain.go", From: " && o.Name == ScaledObjectName(target.Name) {", To: " {"}},
		CaughtBy: []string{"TestChainRefusesEachOffRuleField"},
		Cause:    "an HPA controlled by the ScaledObject of another workload"},
	{Name: "an HPA may be controlled by an owner of any kind", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "if o.controller() && o.Kind == ScaledObjectGVK.Kind &&", To: "if o.controller() &&"}},
		CaughtBy: []string{"TestChainRefusesEachOffRuleField"},
		Cause:    "an owner of another kind"},
	{Name: "an HPA may be controlled by an owner of any apiVersion", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "\t\t\to.APIVersion == ScaledObjectGVK.GroupVersion().String() && o.Name", To: "\t\t\to.Name"}},
		CaughtBy: []string{"TestChainRefusesEachOffRuleField"},
		Cause:    "an owner of another apiVersion"},
	{Name: "an HPA may be owned without being controlled", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "if o.controller() && o.Kind == ScaledObjectGVK.Kind &&", To: "if o.Kind == ScaledObjectGVK.Kind &&"}},
		CaughtBy: []string{"TestChainRefusesEachOffRuleField"},
		Cause:    "owns without controlling it"},
	{Name: "the chain targets a Deployment of any apiVersion", Edits: []mutationtest.Edit{
		{File: "chain.go", From: ` && (t.APIVersion == "" || t.APIVersion == "apps/v1")`, To: ""}},
		CaughtBy: []string{"TestChainRefusesEachOffRuleField"},
		Cause:    "an HPA of a Deployment of another apiVersion"},
	{Name: "the chain targets any kind of apps/v1", Edits: []mutationtest.Edit{
		{File: "chain.go", From: `(t.Kind == "" || t.Kind == "Deployment") && `, To: ""}},
		CaughtBy: []string{"TestChainRefusesEachOffRuleField"},
		Cause:    "StatefulSet"},
	{Name: "a ScaledObject name too long for KEDA is admitted", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "if len(name) > maxScaledObjectName {", To: "if false {"}},
		CaughtBy: []string{"TestScaledObjectNameFitsKEDALabel"},
		Cause:    "a ScaledObject of 64 characters"},
	{Name: "the garbage collector cannot take an owner away", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "if ownersRemovedOnly(old.Metadata.OwnerReferences, obj.Metadata.OwnerReferences) {", To: "if false {"}},
		CaughtBy: []string{"TestHPAOwnersCanBeTakenAway"},
		Cause:    "taking the ScaledObject's reference away"},
	{Name: "an update may add any owner", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "\t\tif !found {\n\t\t\treturn false", To: "\t\tif !found && false {\n\t\t\treturn false"}},
		CaughtBy: []string{"TestHPAOwnersCanBeTakenAway"},
		Cause:    "want the chain's refusal"},
	{Name: "the chain is not registered for the status of HPAs", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `Resources: []string{"horizontalpodautoscalers", "horizontalpodautoscalers/status"}, Scope: &namespaced},`, To: `Resources: []string{"horizontalpodautoscalers"}, Scope: &namespaced},`}},
		CaughtBy: []string{"TestHPAStatusCannotChangeController"},
		Cause:    "the HPA's controller changed through its status"},
	{Name: "the chain does not judge the status of HPAs", Edits: []mutationtest.Edit{
		{File: "chain.go", From: `!(hpa && req.SubResource == "status")`, To: `true`}},
		CaughtBy: []string{"TestHPAStatusCannotChangeController"},
		Cause:    "the HPA's controller changed through its status"},
	{Name: "a status write that changes no owner goes to the webhook", Edits: []mutationtest.Edit{
		{File: "chain.go", From: `const ownersChange = "!has(request.subResource) || request.subResource == '' || " +`, To: `const ownersChange = "true || " +`}},
		CaughtBy: []string{"TestHPAStatusCannotChangeController"},
		Cause:    "a status write of the HPA controller"},
	{Name: "an update may change what blocks the owner's deletion", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "a.controller() == b.controller() &&\n\t\t\t\t(!blocks(a) || blocks(b)) {", To: "a.controller() == b.controller() &&\n\t\t\t\t(!blocks(a) || !blocks(b)) {"}},
		CaughtBy: []string{"TestHPAOwnersCanBeTakenAway"},
		Cause:    "blockOwnerDeletion"},
	{Name: "the garbage collector cannot turn blockOwnerDeletion off", Edits: []mutationtest.Edit{
		{File: "chain.go", From: "(!blocks(a) || blocks(b)) {", To: "blocks(a) == blocks(b) {"}},
		CaughtBy: []string{"TestHPAOwnersCanBeTakenAway"},
		Cause:    "the garbage collector turning blockOwnerDeletion off"},
	{Name: "CreateRoot creates a Deployment whose ScaledObject KEDA cannot reconcile", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if len(so.GetName()) > maxScaledObjectName {", To: "if false {"}},
		CaughtBy: []string{"TestCreateRootRefusesANameKEDACannotReconcile"},
		Cause:    "the deployment was stored"},
	{Name: "an HPA is judged as a ScaledObject", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `decideChain(req, req.Resource.Group == "autoscaling")`, To: `decideChain(req, false)`}},
		CaughtBy: []string{"TestScaleModeChangesKeepOneControlChain", "TestAutoscalerTargetCannotBeRedirected"},
		Cause:    "the HPA KEDA derives from the canonical ScaledObject"},
	{Name: "the chain is not registered for HPAs", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `Resources: []string{"horizontalpodautoscalers", "horizontalpodautoscalers/status"}, Scope: &namespaced},`, To: `Resources: []string{"replicasets"}, Scope: &namespaced},`}},
		CaughtBy: []string{"TestScaleModeChangesKeepOneControlChain"},
		Cause:    "an HPA of its own for deployment web"},
	{Name: "the chain is not registered for ScaledObjects", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `Resources: []string{"scaledobjects"}, Scope: &namespaced},`, To: `Resources: []string{"scaledjobs"}, Scope: &namespaced},`}},
		CaughtBy: []string{"TestScaleModeChangesKeepOneControlChain", "TestAutoscalerTargetCannotBeRedirected"},
		Cause:    "want the chain's refusal"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
