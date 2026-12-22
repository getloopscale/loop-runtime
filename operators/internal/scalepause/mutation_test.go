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
		{File: "pause.go", From: "if _, err := p.Writer.Update(ctx, dep); err != nil {", To: "if err := error(nil); err != nil {"}},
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
		{File: "pause.go", From: "if err := Installed(ctx, p.Reader, p.Registration); err != nil {", To: "if err := Installed(ctx, p.Reader, p.Registration); err != nil && false {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration absent"},
	{Name: "the certification accepts a registration that fails open", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "if got.FailurePolicy == nil || *got.FailurePolicy != admissionregistrationv1.Fail {", To: "if got.FailurePolicy == nil {"},
		{File: "pause.go", From: "if !equality.Semantic.DeepEqual(got.Rules, want.Rules) || !equality.Semantic.DeepEqual(got.NamespaceSelector, want.NamespaceSelector) {", To: "if !equality.Semantic.DeepEqual(got.Rules, want.Rules) {"}},
		CaughtBy: []string{"TestCertificationWaitsForEveryCondition"},
		Cause:    "certified with registration scalepause-test-weakened"},
	{Name: "a root created during the pause starts at its declared replicas", Edits: []mutationtest.Edit{
		{File: "pause.go", From: "\tdep.Spec.Replicas = &zero\n", To: "\t_ = zero\n"}},
		CaughtBy: []string{"TestRootCreatedDuringThePauseStartsPaused"},
		Cause:    "paused: the deployment was created with 2 replicas"},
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
