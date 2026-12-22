// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a protected root is retired", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if r.Protected()[name] {", To: "if false {"}},
		CaughtBy: []string{"TestProtectedRootIsNeverRetired", "TestRootReferencedByAProtectedRootIsProtected"}},
	{Name: "protection does not follow references", Edits: []mutationtest.Edit{
		{File: "record.go", From: "for _, ref := range r.Roots[name].Refs {", To: "for _, ref := range r.Roots[name].Refs[:0] {"}},
		CaughtBy: []string{"TestRootReferencedByAProtectedRootIsProtected"}},
	{Name: "protection follows one reference only", Edits: []mutationtest.Edit{
		{File: "record.go", From: "protected[ref] = true\n\t\t\t\tqueue = append(queue, ref)", To: "protected[ref] = true"}},
		CaughtBy: []string{"TestRootReferencedByAProtectedRootIsProtected"}},
	{Name: "any root of the content is reused", Edits: []mutationtest.Edit{
		{File: "lifecycle.go", From: " && r.reusable(name)", To: ""}},
		CaughtBy: []string{"TestReuseRequiresWholeClosureRetained"}},
	{Name: "reuse looks at the root and not at what it references", Edits: []mutationtest.Edit{
		{File: "record.go", From: "queue = append(queue, root.Refs...)", To: ""}},
		CaughtBy: []string{"TestReuseRequiresWholeClosureRetained"}},
	{Name: "the retirement commits on the latest record", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "r := p.record.clone()", To: "r := p.record.clone()\n\tif cur, err := s.Get(ctx, p.Environment); err == nil {\n\t\tr.version = cur.version\n\t}"}},
		CaughtBy: []string{"TestStaleLeaderRetirementIsRefused"}},
	{Name: "a root with a pending write is retired", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if a.Namespace == r.Namespace && a.Name == name && a.Group == root.Group && a.Resource == root.Resource {", To: "if false {"}},
		CaughtBy: []string{"TestRetirementWaitsForPendingWrites"}},
	{Name: "any object of the root's name is the root", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if obj.GetUID() != root.UID {", To: "if false {"}},
		CaughtBy: []string{"TestDeleteHonorsTheIdentityThatWasRead"}},
	{Name: "the DELETE is not conditional on the version read", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &rv},", To: "Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: func() *string { _ = rv; return nil }()},"}},
		CaughtBy: []string{"TestDeleteIsConditionalOnTheVersionRead"}},
	{Name: "the root is deleted in the background", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "foreground := metav1.DeletePropagationForeground", To: "foreground := metav1.DeletePropagationBackground"}},
		CaughtBy: []string{"TestRootIsGoneOnlyAfterItsDependents"}},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
