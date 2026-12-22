// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package exclusion_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a foreign CREATE is admitted", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: "if req.Operation == admissionv1.Create {", To: "if false {"}},
		CaughtBy: []string{"TestForeignObjectIsNeverTouched"}},
	{Name: "anyone changes the environment label", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: "if before != after {", To: "if before != after && false {"}},
		CaughtBy: []string{"TestForeignObjectIsNeverTouched"}},
	{Name: "a group that failed discovery is left out", Edits: []mutationtest.Edit{
		{File: "absence.go", From: "if discovery.IsGroupDiscoveryFailedError(err) {\n\t\treturn nil, fmt.Errorf(\"%w: %w\", ErrIncompleteListing, err)\n\t}",
			To: "if discovery.IsGroupDiscoveryFailedError(err) {\n\t\terr = nil\n\t}"}},
		CaughtBy: []string{"TestNamespaceFinalizesOnlyAfterAFullListing"}},
	{Name: "a resource that failed to list is left out", Edits: []mutationtest.Edit{
		{File: "absence.go", From: "return fmt.Errorf(\"%w: list %s in %s: %w\", ErrIncompleteListing, gvr, name, err)", To: "continue"}},
		CaughtBy: []string{"TestFailedListingIsNotAbsence"}},
	{Name: "an active namespace is listed like a terminating one", Edits: []mutationtest.Edit{
		{File: "absence.go", From: "if ns.Status.Phase != corev1.NamespaceTerminating {", To: "if false {"}},
		CaughtBy: []string{"TestAbsenceNeedsATerminatingNamespaceListedEmpty"}},
	{Name: "objects left in the namespace are ignored", Edits: []mutationtest.Edit{
		{File: "absence.go", From: "if len(remaining) > 0 {", To: "if false {"}},
		CaughtBy: []string{"TestAbsenceNeedsATerminatingNamespaceListedEmpty"}},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
