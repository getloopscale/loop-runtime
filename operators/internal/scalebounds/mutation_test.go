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
		{File: "admission.go", From: "\tif after != paused {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestLateAutoscalerWriteCannotLeaveThePause", "TestCertificationEndsAWriteAdmittedBeforeThePause", "TestPausedReplicasChangeOnlyToThePausedCount"},
		Cause:    "want the guard's refusal"},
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
	{Name: "the guard fails open on an unreadable paused count", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tpaused, ok, err := pausedCount(so)\n\tif err != nil {\n\t\treturn deny(", To: "\tpaused, ok, err := pausedCount(so)\n\tif err != nil {\n\t\treturn allow\n\t\treturn deny("}},
		CaughtBy: []string{"TestUnreadablePausedCountRefusesTheChange"},
		Cause:    "refus"},
	{Name: "the certification does not write the deployment", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if _, err := p.Writer.Update(ctx, dep); err != nil {", To: "if err := error(nil); err != nil {"},
		{File: "pause.go", From: `if dep.UID != uid || dep.ResourceVersion == "" || dep.ResourceVersion == read {`, To: "if dep.UID != uid {"}},
		CaughtBy: []string{"TestCertificationEndsAWriteAdmittedBeforeThePause"},
		Cause:    "replicas, want 0"},
	{Name: "the certification does not wait for KEDA's Paused condition", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "} else if !ok {", To: "} else if !ok && false {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "before KEDA reports the pause"},
	{Name: "the certification does not check the registration", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := Installed(ctx, p.Reader, p.Registration, p.Guard); err != nil {", To: "if err := Installed(ctx, p.Reader, p.Registration, p.Guard); err != nil && false {"}},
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
		{File: "pause.go", From: "if len(got.MatchConditions) > 0 ||", To: "if false ||"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalebounds-test-conditioned"},
	{Name: "the certification accepts a registration that sends elsewhere", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if !equality.Semantic.DeepEqual(got.ClientConfig.URL, w.ClientConfig.URL) ||", To: "if false ||"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalebounds-test-elsewhere"},
	{Name: "the certification does not probe the guard in the namespace", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := p.guarded(ctx, dep); err != nil {", To: "if err := p.guarded(ctx, dep); err != nil && false {"}},
		CaughtBy: []string{"TestCertificationNeedsTheGuardInTheNamespace"},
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
		{File: "admission.go", From: "\t\tif req.Operation == admissionv1.Update {\n", To: "\t\tif false {\n"}},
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
		{File: "pause.go", From: "\tif scale.Spec.Replicas != 0 {\n", To: "\tif scale.Spec.Replicas != 0 && false {\n"}},
		CaughtBy: []string{"TestScaleThatMovedBeforeTheProbeIsNotYet", "TestCertificationWaitsForEveryCondition"},
		Cause:    "want NotPausedError"},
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
		CaughtBy: []string{"TestFinalizerRemovalCannotReopenACertifiedPause"},
		Cause:    "the removal of the last finalizer of the paused Deployment: want the guard's refusal"},
	{Name: "a ScaledObject being deleted still pauses", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif !found || so.GetDeletionTimestamp() != nil {\n", To: "\tif !found {\n"}},
		CaughtBy: []string{"TestDeletedScaledObjectEndsThePause"},
		Cause:    "the deletion of a Deployment whose ScaledObject is being deleted"},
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
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
