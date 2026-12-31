// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellretirement_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the retirement and names the tests
// that must fail with it (see package mutationtest).
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "the proof counts the parameter", Edits: []mutationtest.Edit{{File: "../barrier/absence.go",
			From: "		if isParameter(o.GetObjectKind().GroupVersionKind().Group, o.resource, o.GetName()) {\n", To: "		if false {\n"}},
			CaughtBy: []string{"TestRetirementReleasesTheParameterOnlyAfterTheProofOfAbsence"},
			Cause:    "holds cellenvironments/environment"},
		{Name: "the Deleted record never releases the parameter", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "			if err := r.releaseParameters(ctx, rec, live); err != nil {", To: "			if err := error(nil); err != nil {"}},
			CaughtBy: []string{"TestRetirementReleasesTheParameterOnlyAfterTheProofOfAbsence"},
			Cause:    "want it released and gone"},
		{Name: "a parameter nobody deletes is released", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "		if p.DeletionTimestamp == nil || !slices.Contains(p.Finalizers, loopruntimev1.CellEnvironmentFinalizer) {", To: "		if !slices.Contains(p.Finalizers, loopruntimev1.CellEnvironmentFinalizer) {"}},
			CaughtBy: []string{"TestRetirementKeepsTheFinalizerOfAParameterNotBeingDeleted"}},
		{Name: "the barrier admits the parameter's release before the record is Deleted", Edits: []mutationtest.Edit{{File: "../barrier/webhook.go",
			From: "\tif r.Phase != PhaseDeleted {\n", To: "\tif false {\n"}},
			CaughtBy: []string{"TestRetirementReleasesTheParameterOnlyAfterTheProofOfAbsence"},
			Cause:    "want the barrier's refusal"},
		{Name: "the retirement acts on any tombstone", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "\tif !covers(reg) {\n", To: "\tif reg.Spec.Tombstone == nil {\n"}},
			CaughtBy: []string{"TestRetirementDoesNothingWithoutATombstoneCoveringTheEpoch"},
			Cause:    "want NoTombstone"},
		{Name: "a tombstone below the registration's epoch starts the retirement", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "t.DeletedUpToEpoch >= reg.Spec.Epoch && ", To: ""}},
			CaughtBy: []string{"TestRetirementDoesNothingWithoutATombstoneCoveringTheEpoch"},
			Cause:    "a tombstone below the epoch"},
		{Name: "a tombstone without the deletion's revision starts the retirement", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: " && t.DeletedAtRevision >= 1", To: ""}},
			CaughtBy: []string{"TestRetirementDoesNothingWithoutATombstoneCoveringTheEpoch"},
			Cause:    "without the deletion's revision"},
		{Name: "the namespaces of an open record are not held", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "\tif rec.Phase == barrier.PhaseOpen {\n\t\tif err := r.hold(", To: "\tif false {\n\t\tif err := r.hold("}},
			CaughtBy: []string{"TestRetirementHoldsAnOpenRecordsNamespacesBeforeTheClose", "TestRetirementOfAnEnvironmentWithoutARecordEndsDeletedAtTheTombstonesKey"},
			Cause:    "has no hold of the operator"},
		{Name: "the label list and the record are not compared", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "\tif len(extra) > 0 || (rec.Phase == barrier.PhaseOpen && !slices.Equal(names, recorded)) {", To: "\tif len(extra) < 0 {"}},
			CaughtBy: []string{"TestRetirementDeletesNothingWhenTheLabelListAndTheRecordDisagree"}},
		{Name: "a namespace off the record is accepted after the close", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "\tif len(extra) > 0 || (rec.Phase", To: "\tif len(extra) < 0 || (rec.Phase"}},
			CaughtBy: []string{"TestRetirementDeletesNothingWhenTheLabelListAndTheRecordDisagree"},
			Cause:    "after the close with a namespace off the record"},
		{Name: "the listing that proved the absence is kept with no namespace", Edits: []mutationtest.Edit{{File: "../barrier/absence.go",
			From: "Namespaces: len(labeled.Items)}", To: "Namespaces: 0}"}},
			CaughtBy: []string{"TestRetirementOfAnEnvironmentWithoutARecordEndsDeletedAtTheTombstonesKey"},
			Cause:    "want one namespace and the list's resourceVersion"},
		{Name: "the deletion's key is not recorded", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "\t}\n\tif err := r.recordKey(ctx, env, reg); err != nil {", To: "\t}\n\tif err := error(nil); err != nil {"}},
			CaughtBy: []string{"TestRetirementOfAnEnvironmentWithoutARecordEndsDeletedAtTheTombstonesKey"},
			Cause:    "want epoch 3 revision 7"},
		{Name: "a tombstone raised after the end is not recorded", Edits: []mutationtest.Edit{{File: "retirement.go",
			From: "\t\tif err := r.recordKey(ctx, env, reg); err != nil {\n\t\t\treturn envdeletion.Outcome{}, err\n\t\t}\n\t\treturn envdeletion.Outcome{Phase: envdeletion.PhaseDeleted}, nil", To: "\t\treturn envdeletion.Outcome{Phase: envdeletion.PhaseDeleted}, nil"}},
			CaughtBy: []string{"TestRetirementRecordsATombstoneRaisedAfterTheEnd"},
			Cause:    "want epoch 2 revision 5"},
	})
}
