// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package envdeletion_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the deletion step and names the
// tests that must fail with it, and what they must say (see package mutationtest).
var mutants = []mutationtest.Mutant{
	// The barrier refuses the DELETE before the drain too (#1786): the store puts no deletion
	// on record and the cleanup admission refuses it. The mutant turns both off as well, so the
	// deletion's own wait is what the test meets.
	{Name: "the deletion does not wait for the writes admitted before the close", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\tif len(open) > 0 {\n\t\tids :=", To: "\tif len(open) > 0 && false {\n\t\tids :="},
		{File: "deletion.go", From: "\tif !r.Drained() {\n\t\treturn pending(ReasonEvidenceUnavailable", To: "\tif false {\n\t\treturn pending(ReasonEvidenceUnavailable"},
		{File: "../barrier/cleanup.go", From: "\tif !r.Drained() {\n\t\treturn deny(req, fmt.Sprintf(\"the record of %s is %s with %d pending", To: "\tif false {\n\t\treturn deny(req, fmt.Sprintf(\"the record of %s is %s with %d pending"},
		{File: "../barrier/record.go", From: "\t\tif !r.Drained() {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s with %d pending\", ErrNotDrained, environment, r.Phase, len(r.Pending))\n\t\t}\n\t\tif !slices.Contains(r.Namespaces, namespace) {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is not a namespace of %s\", ErrOutsideEnvironment, namespace, environment)\n\t\t}\n\t\tif marked, ok", To: "\t\tif false {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s with %d pending\", ErrNotDrained, environment, r.Phase, len(r.Pending))\n\t\t}\n\t\tif !slices.Contains(r.Namespaces, namespace) {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is not a namespace of %s\", ErrOutsideEnvironment, namespace, environment)\n\t\t}\n\t\tif marked, ok"}},
		CaughtBy: []string{"TestAdmittedCreateHeldDuringTheDeletionKeepsItPending"},
		Cause:    "want DeletionPending with EvidenceUnavailable"},
	{Name: "the deletion of a namespace is not put on record", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\t\tif err := d.Writes.MarkDeleting(ctx, environment, n.Name, uid); err != nil {", To: "\t\tif err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestApplicationNamespaceIsDeletedFirst"},
		Cause:    "has no deletion of namespace"},
	{Name: "a namespace another writer deletes is not put on record", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\t\tif n == nil {\n\t\t\tcontinue\n\t\t}\n\t\tuid, rv := n.UID, n.ResourceVersion", To: "\t\tif n == nil || n.DeletionTimestamp != nil {\n\t\t\tcontinue\n\t\t}\n\t\tuid, rv := n.UID, n.ResourceVersion"}},
		CaughtBy: []string{"TestNamespaceAnotherWriterDeletesStillTakesItsReleases"},
		Cause:    "has no deletion of namespace"},
	{Name: "a namespace already being deleted is deleted again", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\t\tif n.DeletionTimestamp != nil {\n\t\t\tcontinue\n\t\t}\n\t\tif err := d.Client.Delete(", To: "\t\tif err := d.Client.Delete("}},
		CaughtBy: []string{"TestNamespaceAnotherWriterDeletesStillTakesItsReleases"},
		Cause:    "of a namespace already being deleted"},
	{Name: "a namespace of another UID is deleted", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\tif n.UID != types.UID(ns.UID) {\n\t\treturn nil, fmt.Sprintf", To: "\tif false {\n\t\treturn nil, fmt.Sprintf"}},
		CaughtBy: []string{"TestNamespaceOfAnotherIdentityIsNotDeleted"},
		Cause:    "want NamespaceNotExclusive"},
	{Name: "the registration and the record are not compared", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\tif !slices.Equal(names, recorded) {", To: "\tif false {"}},
		CaughtBy: []string{"TestNamespacesMustBeTheRecordsAndTheRegistrations"},
		Cause:    "want NamespaceNotExclusive"},
	{Name: "a namespace without its hold is deleted", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\tif _, err := d.Verifier.Inventory(ctx, ns.Name, r.GVRs()); err != nil {", To: "\tif err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestNamespaceWithoutItsHoldIsNotDeleted"},
		Cause:    "want NamespaceNotExclusive"},
	{Name: "the inventory does not read the hold", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "\tif err := v.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: HoldName}, hold); err != nil {\n\t\tif apierrors.IsNotFound(err) {\n\t\t\treturn nil, fmt.Errorf(\"%w: namespace %s has no hold\"", To: "\tif err := error(nil); err != nil {\n\t\tif apierrors.IsNotFound(err) {\n\t\t\treturn nil, fmt.Errorf(\"%w: namespace %s has no hold\""},
		{File: "../barrier/absence.go", From: "\tif err := held(hold); err != nil {\n\t\treturn nil, err\n\t}\n\tresources, err := v.resources(recorded)", To: "\t_ = hold\n\tresources, err := v.resources(recorded)"}},
		CaughtBy: []string{"TestNamespaceWithoutItsHoldIsNotDeleted"},
		Cause:    "want NamespaceNotExclusive"},
	{Name: "the namespaces are deleted in the registration's order", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\tsort.SliceStable(ordered, func(i, j int) bool { return rank[ordered[i].Role] < rank[ordered[j].Role] })", To: "\t_ = sort.SliceStable"}},
		CaughtBy: []string{"TestApplicationNamespaceIsDeletedFirst"},
		Cause:    "were deleted in the order"},
	{Name: "the release's finalizer goes before the namespace controller deletes it", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\t\tif rel.DeletionTimestamp == nil || rel.Spec.Identity.EnvironmentUID != environment ||", To: "\t\tif rel.Spec.Identity.EnvironmentUID != environment ||"}},
		CaughtBy: []string{"TestTerminatingNamespaceTakesTheReleases"},
		// The barrier refuses the early removal before the release loses its finalizer: it names
		// no attempt and its release is not being deleted (#1528).
		Cause: "only the release of a hold, of a deleted release or of a deleted parameter may name none"},
	{Name: "the release's finalizer is kept", Edits: []mutationtest.Edit{
		{File: "deletion.go", From: "\tfor _, ns := range ordered {\n\t\tif err := d.releaseReleases(ctx, environment, ns); err != nil {", To: "\tfor _, ns := range ordered[:0] {\n\t\tif err := d.releaseReleases(ctx, environment, ns); err != nil {"}},
		CaughtBy: []string{"TestTerminatingNamespaceTakesTheReleases", "TestAdmittedCreateHeldDuringTheDeletionKeepsItPending"},
		Cause:    "once the namespace"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
