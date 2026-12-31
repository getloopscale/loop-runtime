// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each guard that leaves an operator cell's namespace to its retirement (#2030), removed, must
// fail the test that names it, for the cause it names.
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "core deletes the namespace of an operator cell again", Edits: []mutationtest.Edit{
			{File: "environment_controller.go", From: "\tif retiredByTheCell {\n\t\t// The cell operator's retirement", To: "\tif retiredByTheCell && false {\n\t\t// The cell operator's retirement"}},
			CaughtBy: []string{"TestEnvironmentDelete_LeavesTheNamespaceOfAnOperatorCellToItsRetirement", "TestEnvironmentDelete_LeavesADeliveryNamespaceToItsRetirement"},
			Cause:    "namespace deletes"},
		{Name: "the delivery label does not keep a namespace for the retirement", Edits: []mutationtest.Edit{
			{File: "environment_controller.go", From: "\tif ns.Labels[LabelDeliveryNamespace] == \"true\" {\n\t\treturn true, nil\n\t}", To: "\tif false {\n\t\treturn true, nil\n\t}"}},
			CaughtBy: []string{"TestEnvironmentDelete_LeavesADeliveryNamespaceToItsRetirement"},
			Cause:    "deletes for a delivery namespace"},
		{Name: "an operator cell does not keep its namespace for the retirement", Edits: []mutationtest.Edit{
			{File: "environment_controller.go", From: "\treturn mode == loopruntimev1.CellDeliveryOperator, nil\n}", To: "\treturn mode == loopruntimev1.CellDeliveryOperator && false, nil\n}"}},
			CaughtBy: []string{"TestEnvironmentDelete_LeavesTheNamespaceOfAnOperatorCellToItsRetirement"},
			Cause:    "namespace deletes to a cell that delivers by operator"},
	})
}
