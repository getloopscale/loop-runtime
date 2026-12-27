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
	})
}
