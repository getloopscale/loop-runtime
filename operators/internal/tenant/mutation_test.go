// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

const (
	gitopsSteps     = "tenant_gitops.go"
	argoProvisioner = "../argocd/real_provisioner.go"
	orphanTest      = "TestTheApplicationOfAnOperatorDeliveredEnvironmentGoesAndItsWorkloadStays"
	orphanFailure   = "is still there"
	gitopsPathTest  = "TestATenantNeedsTheGitOpsPathOnlyForAnEnvironmentOnIt"
)

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "the Application of a delivered environment keeps its resources finalizer", Edits: []mutationtest.Edit{
			{File: argoProvisioner, From: "	if len(kept) != len(finalizers) {", To: "	if false {"}},
			CaughtBy: []string{orphanTest}, Cause: orphanFailure},
		{Name: "the Application of a delivered environment is never removed", Edits: []mutationtest.Edit{
			{File: gitopsSteps, From: "	if err := r.orphanDeliveryApplications(ctx, tenant); err != nil {", To: "	if err := error(nil); err != nil {"}},
			CaughtBy: []string{orphanTest}, Cause: orphanFailure},
		{Name: "the removal skips the Applications of delivered environments", Edits: []mutationtest.Edit{
			{File: gitopsSteps, From: "		if !delivered[name] {", To: "		if delivered[name] {"}},
			CaughtBy: []string{orphanTest}, Cause: orphanFailure},
		{Name: "a preview alone makes no GitOps path", Edits: []mutationtest.Edit{
			{File: gitopsSteps, From: "	if len(previews) > 0 {\n\t\treturn true", To: "	if false {\n\t\treturn true"}},
			CaughtBy: []string{gitopsPathTest}, Cause: "a preview alone: needs the GitOps path false"},
		{Name: "an environment of the operator makes the GitOps path", Edits: []mutationtest.Edit{
			{File: gitopsSteps, From: "		if onTheGitOpsPath(&tenant.Spec.Environments[i]) {\n\t\t\treturn true", To: "		if !onTheGitOpsPath(&tenant.Spec.Environments[i]) || true {\n\t\t\treturn true"}},
			CaughtBy: []string{gitopsPathTest}, Cause: "only environments of the operator: needs the GitOps path true"},
	})
}
