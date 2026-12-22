// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it, and what they must say (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a protected root is retired", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if r.Protected()[name] {", To: "if false {"}},
		CaughtBy: []string{"TestProtectedRootIsNeverRetired", "TestRootReferencedByAProtectedRootIsProtected"},
		Cause:    "want the root is protected"},
	{Name: "protection does not follow references", Edits: []mutationtest.Edit{
		{File: "record.go", From: "for _, ref := range r.Roots[name].Refs {", To: "for _, ref := range r.Roots[name].Refs[:0] {"}},
		CaughtBy: []string{"TestRootReferencedByAProtectedRootIsProtected"},
		Cause:    "wrk-r1: got <nil>, want the root is protected"},
	{Name: "protection follows one reference only", Edits: []mutationtest.Edit{
		{File: "record.go", From: "protected[ref] = true\n\t\t\t\tqueue = append(queue, ref)", To: "protected[ref] = true"}},
		CaughtBy: []string{"TestRootReferencedByAProtectedRootIsProtected"},
		Cause:    "srv-r1: got <nil>, want the root is protected"},
	{Name: "revision 0 is confirmed", Edits: []mutationtest.Edit{
		{File: "lifecycle.go", From: "if revision <= 0 {", To: "if revision < 0 {"}},
		CaughtBy: []string{"TestRevisionZeroIsRefused"},
		Cause:    "revision 0 was confirmed"},
	{Name: "any root of the content is reused", Edits: []mutationtest.Edit{
		{File: "lifecycle.go", From: " && r.reusable(name)", To: ""}},
		CaughtBy: []string{"TestReuseRequiresWholeClosureRetained"},
		Cause:    "srv-r2 of revision 3 is Retiring"},
	{Name: "reuse looks at the root and not at what it references", Edits: []mutationtest.Edit{
		{File: "record.go", From: "queue = append(queue, root.Refs...)", To: ""}},
		CaughtBy: []string{"TestReuseRequiresWholeClosureRetained", "TestReuseFollowsTheWholeChain"},
		Cause:    "reused a"},
	{Name: "reuse looks one reference deep", Edits: []mutationtest.Edit{
		{File: "record.go", From: "queue = append(queue, root.Refs...)", To: "if n == name {\n\t\t\tqueue = append(queue, root.Refs...)\n\t\t}"}},
		CaughtBy: []string{"TestReuseFollowsTheWholeChain"},
		Cause:    "revision 3 reused a gateway whose chain reaches a retiring root"},
	{Name: "a root of a later revision is reused", Edits: []mutationtest.Edit{
		{File: "lifecycle.go", From: " && root.Revision < revision", To: ""}},
		CaughtBy: []string{"TestReuseNeedsAnEarlierRevision"},
		Cause:    "revision 2 reused a root of revision 3"},
	{Name: "the retirement commits on the latest record", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "err = s.Writes.Commit(ctx, p.environment, b)",
			To: "err = s.Writes.Change(ctx, p.environment, func(cur *barrier.Record) (bool, error) {\n\t\tcur.Extra = b.Extra\n\t\treturn true, nil\n\t})"}},
		CaughtBy: []string{"TestStaleLeaderRetirementIsRefused", "TestAdmissionBetweenPlanAndCommitRefusesTheRetirement"},
		Cause:    "want the record changed since the decision was taken"},
	{Name: "a root with a pending write is retired", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if a.Namespace == r.Namespace && a.Name == name && a.Group == root.Group && a.Resource == root.Resource {", To: "if false {"}},
		CaughtBy: []string{"TestRetirementWaitsForPendingWrites"},
		Cause:    "want the root cannot be retired now"},
	{Name: "any object of the root's name is the root", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "list.Items[0].GetUID() != root.UID && root.UID != \"\"", To: "false"}},
		CaughtBy: []string{"TestDeleteHonorsTheIdentityThatWasRead"},
		Cause:    "srv-r1 is Terminating"},
	{Name: "the DELETE is not conditional on the version read", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &rv},",
			To: "Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: func() *string { _ = rv; return nil }()},"}},
		CaughtBy: []string{"TestDeleteIsConditionalOnTheVersionRead"},
		Cause:    "the DELETE after the change was not refused"},
	{Name: "a 404 of the root's collection is absence", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "return root.State, fmt.Errorf(\"%w: the listing of %s answered 404\", ErrUnknown, root.GVR())",
			To: "return d.gone(ctx, environment, r.Namespace, root)"}},
		CaughtBy: []string{"TestUnservedVersionIsNotAbsence"},
		Cause:    "an unserved version counted as absence"},
	{Name: "a root without a UID is deleted by name", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if root.UID == \"\" {\n\t\treturn root.State, fmt.Errorf(\"%w: %s has an object", To: "if false {\n\t\treturn root.State, fmt.Errorf(\"%w: %s has an object"}},
		CaughtBy: []string{"TestUnknownIdentityIsRecoveredBeforeDeletion"},
		Cause:    "a root without a UID was deleted"},
	{Name: "a retiring root never learns its UID", Edits: []mutationtest.Edit{
		{File: "lifecycle.go", From: "case root.State != StateRetiring:", To: "case root.State != StatePreparing:"}},
		CaughtBy: []string{"TestUnknownIdentityIsRecoveredBeforeDeletion"},
		Cause:    "the UID of the retiring root"},
	{Name: "the root is deleted in the background", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "foreground := metav1.DeletePropagationForeground", To: "foreground := metav1.DeletePropagationBackground"}},
		CaughtBy: []string{"TestRootIsGoneOnlyAfterItsDependents"},
		Cause:    "was not deleted in the foreground"},
	{Name: "the root is Gone with a dependent left", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if len(owned) > 0 {", To: "if len(owned) > 0 && false {"}},
		CaughtBy: []string{"TestRootIsGoneOnlyAfterItsDependents"},
		Cause:    "with its object gone and a dependent left"},
	{Name: "the barrier drops the roots when it writes", Edits: []mutationtest.Edit{
		{File: "../barrier/record.go", From: "\t\tdata[k] = v\n", To: "\t\t_ = v\n"}},
		CaughtBy: []string{"TestRetirementWaitsForPendingWrites"},
		Cause:    "holds no roots"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
