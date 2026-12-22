// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalepause_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it, and what they must say (see package mutationtest). The first
// one is the code before the guard: the resourceVersion alone does not keep a pause.
var mutants = []mutationtest.Mutant{
	{Name: "the guard admits every change of replicas", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "if ok && after != paused {", To: "if ok && after != paused && false {"}},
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
		CaughtBy: []string{"TestLateAutoscalerWriteCannotLeaveThePause", "TestPausedReplicasChangeOnlyToThePausedCount"},
		Cause:    "want the guard's refusal"},
	{Name: "the guard is not registered for the deployment", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `Resources: []string{"deployments", "deployments/scale"}, Scope: &namespaced},`, To: `Resources: []string{"deployments/scale"}, Scope: &namespaced},`}},
		CaughtBy: []string{"TestPausedReplicasChangeOnlyToThePausedCount"},
		Cause:    "an update of the deployment: want the guard's refusal"},
	{Name: "the guard fails open when it cannot read the ScaledObject", Edits: []mutationtest.Edit{
		{File: "admission.go", From: `return deny("cannot tell whether deployment %s/%s is paused: %v", req.Namespace, req.Name, err)`, To: `return allow`}},
		CaughtBy: []string{"TestUnreadablePausedCountRefusesTheChange", "TestFailedReadOfTheScaledObjectRefusesTheChange"},
		Cause:    "refus"},
	{Name: "the certification does not write the deployment", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if _, err := p.Writer.Update(ctx, dep); err != nil {", To: "if err := error(nil); err != nil {"},
		{File: "pause.go", From: `if dep.UID != uid || dep.ResourceVersion == "" || dep.ResourceVersion == read {`, To: "if dep.UID != uid {"}},
		CaughtBy: []string{"TestCertificationEndsAWriteAdmittedBeforeThePause"},
		Cause:    "replicas, want 0"},
	{Name: "the certification does not read the deployment's replicas", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {", To: "if dep.Spec.Replicas == nil {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "before KEDA scales to zero"},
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
		Cause:    "certified with registration scalepause-test-fails-open"},
	{Name: "the certification accepts a registration of other namespaces", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if !equality.Semantic.DeepEqual(got.Rules, w.Rules) || !equality.Semantic.DeepEqual(got.NamespaceSelector, w.NamespaceSelector) {", To: "if !equality.Semantic.DeepEqual(got.Rules, w.Rules) {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalepause-test-other-ns"},
	{Name: "the certification accepts a registration of other operations", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if !equality.Semantic.DeepEqual(got.Rules, w.Rules) || !equality.Semantic.DeepEqual(got.NamespaceSelector, w.NamespaceSelector) {", To: "if !equality.Semantic.DeepEqual(got.NamespaceSelector, w.NamespaceSelector) {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalepause-test-update-only"},
	{Name: "the certification accepts a registration with conditions", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if len(got.MatchConditions) > 0 ||", To: "if false ||"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalepause-test-conditioned"},
	{Name: "the certification accepts a registration that sends elsewhere", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if !equality.Semantic.DeepEqual(got.ClientConfig.URL, w.ClientConfig.URL) ||", To: "if false ||"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalepause-test-elsewhere"},
	{Name: "the certification does not probe the guard in the namespace", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if err := p.guarded(ctx, dep); err != nil {", To: "if err := p.guarded(ctx, dep); err != nil && false {"}},
		CaughtBy: []string{"TestCertificationNeedsTheGuardInTheNamespace"},
		Cause:    "want its error, got <nil>"},
	{Name: "the certification accepts a write that did not move the resourceVersion", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `if dep.UID != uid || dep.ResourceVersion == "" || dep.ResourceVersion == read {`, To: "if dep.UID != uid {"}},
		CaughtBy: []string{"TestCertificationNeedsItsWriteToMoveTheResourceVersion"},
		Cause:    "want the error, got <nil>"},
	{Name: "the pause takes a ScaledObject of another target", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `		return fmt.Errorf("scalepause: ScaledObject %s/%s does not target deployment %s", so.GetNamespace(), so.GetName(), target)`, To: "\t\treturn nil"}},
		CaughtBy: []string{"TestScaledObjectOfAnotherTargetIsRefused"},
		Cause:    "through the ScaledObject of a Rollout"},
	{Name: "the pause takes a ScaledObject of a Rollout of the same name", Edits: []mutationtest.Edit{
		{File: "pause.go", From: `(ref["kind"] != "" && ref["kind"] != "Deployment") ||`, To: "false ||"}},
		CaughtBy: []string{"TestScaledObjectOfAnotherTargetIsRefused"},
		Cause:    "AtCreate accepted a ScaledObject that targets a Rollout"},
	{Name: "CreateRoot creates the Deployment before its ScaledObject", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tif _, err := p.Writer.Create(ctx, so); err != nil {\n\t\treturn fmt.Errorf(\"scalepause: create ScaledObject %s/%s: %w\", so.GetNamespace(), so.GetName(), err)\n\t}\n\tif _, err := p.Writer.Create(ctx, dep); err != nil {\n\t\treturn fmt.Errorf(\"scalepause: create deployment %s/%s: %w\", dep.Namespace, dep.Name, err)\n\t}",
			To: "\tif _, err := p.Writer.Create(ctx, dep); err != nil {\n\t\treturn fmt.Errorf(\"scalepause: create deployment %s/%s: %w\", dep.Namespace, dep.Name, err)\n\t}\n\tif _, err := p.Writer.Create(ctx, so); err != nil {\n\t\treturn fmt.Errorf(\"scalepause: create ScaledObject %s/%s: %w\", so.GetNamespace(), so.GetName(), err)\n\t}"}},
		CaughtBy: []string{"TestRootIsNeverCreatedWithoutItsScaledObject"},
		Cause:    "the Deployment was created although its ScaledObject was not"},
	{Name: "the guard admits a Deployment created under a pause", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tcase admissionv1.Create:\n", To: "\tcase admissionv1.Create:\n\t\treturn allow\n"}},
		CaughtBy: []string{"TestDeploymentCreatedUnderAPauseStartsAtThePausedCount"},
		Cause:    "want the guard's refusal"},
	{Name: "the guard is not registered for CREATE", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},", To: "Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},"}},
		CaughtBy: []string{"TestDeploymentCreatedUnderAPauseStartsAtThePausedCount"},
		Cause:    "want the guard's refusal"},
	{Name: "a 404 from the listing of ScaledObjects reads as no pause", Edits: []mutationtest.Edit{
		{File: "admission.go", From: "\tif err != nil {\n\t\treturn nil, fmt.Errorf(\"list ScaledObject", To: "\tif err != nil {\n\t\treturn nil, nil\n\t}\n\tif err != nil {\n\t\treturn nil, fmt.Errorf(\"list ScaledObject"}},
		CaughtBy: []string{"TestUnservedScaledObjectRefusesTheChange", "TestFailedReadOfTheScaledObjectRefusesTheChange"},
		Cause:    "was admitted"},
	{Name: "a root created during the pause starts at its declared replicas", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tdep.Spec.Replicas = &zero\n", To: "\t_ = zero\n"}},
		CaughtBy: []string{"TestRootCreatedDuringThePauseStartsPaused"},
		Cause:    "paused is paused at 0 replicas by ScaledObject paused-scaledobject; 2 is refused"},
	{Name: "a root created during the pause starts with its ScaledObject running", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tannotations[PausedReplicasAnnotation] = \"0\"\n\tso.SetAnnotations(annotations)\n\treturn nil\n}", To: "\tso.SetAnnotations(annotations)\n\treturn nil\n}"}},
		CaughtBy: []string{"TestRootCreatedDuringThePauseStartsPaused"},
		Cause:    "paused: the ScaledObject was created with paused-replicas"},
	{Name: "AtCreate takes the ScaledObject of another deployment", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "so.GetName() != ScaledObjectName(dep.Name) ||", To: "false ||"}},
		CaughtBy: []string{"TestRootCreatedDuringThePauseStartsPaused"},
		Cause:    "accepted the ScaledObject of another deployment"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
