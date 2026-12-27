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
	{Name: "a Service root is retired without a route check", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if routable && s.Drained == nil {", To: "if routable && s.Drained == nil && false {"}},
		CaughtBy: []string{"TestServiceRootIsNotRetiredWithoutARouteCheck"},
		Cause:    "decided retirable without a route check"},
	{Name: "a route to a retiring root is admitted", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "if root.State != StatePreparing && root.State != StateRetained {\n\t\t\treturn fmt.Errorf(\"%w: %s %s/%s leads to %s", To: "if false {\n\t\t\treturn fmt.Errorf(\"%w: %s %s/%s leads to %s"}},
		CaughtBy: []string{"TestRouteToARootThatIsNotLiveIsRefused"},
		Cause:    "a route to the retiring srv-r1 was admitted"},
	{Name: "a route to a Service of another namespace is admitted", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "if ref.Namespace != a.Namespace {\n\t\t\treturn fmt.Errorf(\"%w: %s %s/%s leads to Service", To: "if false {\n\t\t\treturn fmt.Errorf(\"%w: %s %s/%s leads to Service"}},
		CaughtBy: []string{"TestRouteToARootThatIsNotLiveIsRefused"},
		Cause:    "a route to a Service of another namespace was admitted"},
	{Name: "a route to a TraefikService of another namespace is admitted", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "if ref.Namespace != a.Namespace {\n\t\t\t\treturn fmt.Errorf(\"%w: %s %s/%s leads to TraefikService", To: "if false {\n\t\t\t\treturn fmt.Errorf(\"%w: %s %s/%s leads to TraefikService"}},
		CaughtBy: []string{"TestRouteToARootThatIsNotLiveIsRefused"},
		Cause:    "a route to a TraefikService of another namespace was admitted"},
	{Name: "a route to another provider's service is admitted", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "\t\tdefault:\n\t\t\treturn fmt.Errorf(", To: "\t\tdefault:\n\t\t\tcontinue\n\t\t\treturn fmt.Errorf("}},
		CaughtBy: []string{"TestRouteToARootThatIsNotLiveIsRefused"},
		Cause:    "a route to a service of the Kubernetes provider by name was admitted"},
	{Name: "every Service of the platform's namespace is admitted", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "if PlatformServices[ref] {", To: "if ref.Namespace == \"keda\" {"}},
		CaughtBy: []string{"TestRouteToARootThatIsNotLiveIsRefused"},
		Cause:    "a route to another Service of the interceptor's namespace was admitted"},
	{Name: "a platform Service is admitted by its name alone", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "if PlatformServices[ref] {", To: "if PlatformServices[barrier.ServiceRef{Namespace: \"keda\", Name: ref.Name}] {"}},
		CaughtBy: []string{"TestRouteToARootThatIsNotLiveIsRefused"},
		Cause:    "a route to a Service named as the interceptor in another namespace was admitted"},
	{Name: "the barrier's admission of the roots leaves the routes out", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "return LiveRoutes(b, a)", To: "return nil"}},
		CaughtBy: []string{"TestRouteToARootThatIsNotLiveIsRefused"},
		Cause:    "a route to the retiring srv-r1 was admitted"},
	{Name: "a root is drained with a write of its namespace pending", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "\t\t\tif a.Namespace == r.Namespace {\n\t\t\t\treturn Plan{}, fmt.Errorf(\"%w: write %s to %s/%s is pending in the namespace", To: "\t\t\tif a.Namespace == r.Namespace && false {\n\t\t\t\treturn Plan{}, fmt.Errorf(\"%w: write %s to %s/%s is pending in the namespace"}},
		CaughtBy: []string{"TestRetirementWaitsForThePendingWritesOfTheNamespace"},
		Cause:    "with a write of its namespace pending"},
	{Name: "a routed root is retired", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if err := s.Drained(ctx, r.Namespace, root); err != nil {", To: "if err := s.Drained(ctx, r.Namespace, root); err != nil && false {"}},
		CaughtBy: []string{"TestRetirementWaitsUntilTheRootIsDrained"},
		Cause:    "srv-r1 was decided retirable while routed"},
	{Name: "an owner of another namespace names a root", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "if namespace != rootNamespace {", To: "if namespace != rootNamespace && false {"}},
		CaughtBy: []string{"TestDependentInAnotherNamespaceIsNotTheRoots"},
		Cause:    "a dependent in another namespace was refused"},
	{Name: "an owner is named by name once its UID is known", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "return ref.UID == root.UID", To: "return ref.UID == root.UID || ref.Name == root.Name"}},
		CaughtBy: []string{"TestDependentOfARootThatIsNotLiveIsRefused"},
		Cause:    "a dependent of another object named srv-r1 was refused"},
	{Name: "the barrier admits a dependent of a root that is not live", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "if root.State == StatePreparing || root.State == StateRetained {", To: "if true {"}},
		CaughtBy: []string{"TestDependentOfARootThatIsNotLiveIsRefused"},
		Cause:    "a dependent of the retiring srv-r1 was admitted"},
	{Name: "an owner is matched by UID only", Edits: []mutationtest.Edit{
		{File: "owners.go", From: "return err != nil || gv.Group == root.Group && ref.Name == root.Name", To: "return false && err != nil && gv.Group == root.Group"}},
		CaughtBy: []string{"TestRetirementWaitsForADependentOfARootWithoutUID"},
		Cause:    "srv-r2 was retired by name with a dependent write pending"},
	{Name: "the store skips its admission check", Edits: []mutationtest.Edit{
		{File: "../barrier/record.go", From: "if s.Admissible != nil {", To: "if false {"}},
		CaughtBy: []string{"TestDependentOfARootThatIsNotLiveIsRefused"},
		Cause:    "a dependent of the retiring srv-r1 was admitted"},
	{Name: "a root is retired with a dependent write pending", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if a, ok := dependentPending(b, r.Namespace, root); ok {", To: "if a, ok := dependentPending(b, r.Namespace, root); ok && false {"}},
		CaughtBy: []string{"TestRetirementWaitsForAPendingDependentWrite"},
		Cause:    "srv-r1: got <nil>, want the root cannot be retired now"},
	{Name: "a protected root is retired", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if r.Protected()[name] {", To: "if false {"}},
		CaughtBy: []string{"TestProtectedRootIsNeverRetired", "TestARootIsRetiredOnceTheConfirmedRevisionWroteTheRootsItReuses"},
		Cause:    "want the root is protected"},
	{Name: "a root is retired before the confirmed revision wrote the roots it reuses", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if other, by := r.unwritten(); other != \"\" {", To: "if other, by := r.unwritten(); other != \"\" && false {"}},
		CaughtBy: []string{"TestARootIsRetiredOnceTheConfirmedRevisionWroteTheRootsItReuses"},
		Cause:    "wrk-r1: got <nil>, want the root cannot be retired now"},
	{Name: "a root counts as written by the revision it was created for", Edits: []mutationtest.Edit{
		{File: "record.go", From: "\tif r.Written != 0 {\n\t\treturn r.Written", To: "\tif false {\n\t\treturn r.Written"}},
		CaughtBy: []string{"TestARootIsRetiredOnceTheConfirmedRevisionWroteTheRootsItReuses"},
		Cause:    "plan the retirement of wrk-r1"},
	{Name: "the pass keeps the references a root had at its creation", Edits: []mutationtest.Edit{
		{File: "lifecycle.go", From: "\t\t\troot.Refs = refs\n", To: "\n"}},
		CaughtBy: []string{"TestAReusedRootReferencesWhatTheRevisionThatWroteItLastRefersTo"},
		Cause:    "revision 3 did not reuse gw-r1"},
	{Name: "the pass of a revision neither confirmed nor candidate is recorded", Edits: []mutationtest.Edit{
		{File: "lifecycle.go", From: "if revision != r.Confirmed && revision != r.Candidate {", To: "if false {"}},
		CaughtBy: []string{"TestThePassOfARevisionIsRecordedOnlyForTheConfirmedOrTheCandidate"},
		Cause:    "the pass of revision 1 was recorded once revision 2 was confirmed"},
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
		{File: "retire.go", From: "err = s.Writes.CommitExtra(ctx, p.environment, p.record, extra)",
			To: "err = s.Writes.ChangeExtra(ctx, p.environment, func(_ barrier.Record, cur map[string]string) (bool, error) {\n\t\tcur[keyRoots] = extra[keyRoots]\n\t\treturn true, nil\n\t})"}},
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
			To: "return d.gone(ctx, environment, b, r, root)"}},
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
	{Name: "the decision on a root is written on a newer record", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "err := d.Store.Writes.CommitExtra(ctx, environment, b, extra)",
			To: "err := d.Store.Writes.ChangeExtra(ctx, environment, func(_ barrier.Record, cur map[string]string) (bool, error) {\n\t\tcur[keyRoots] = extra[keyRoots]\n\t\treturn true, nil\n\t})"}},
		CaughtBy: []string{"TestGoneIsDecidedOnTheRecordItRead"},
		Cause:    "a decision on an older record was written"},
	{Name: "a root without a UID has no dependents", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "return err != nil || gv.Group == o.Group && ref.Name == o.Name", To: "return false && err != nil && gv.Group == o.Group"}},
		CaughtBy: []string{"TestRootWithoutAUIDIsNotGoneWhileADependentIsLeft"},
		Cause:    "with its dependent left"},
	{Name: "the dependents are looked for only where discovery points", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "owned, err := d.Dependents.Owned(ctx, r.Namespace, owner, b.GVRs())", To: "owned, err := d.Dependents.Owned(ctx, r.Namespace, owner, nil)"}},
		CaughtBy: []string{"TestDependentOfARecordedResourceIsFound"},
		Cause:    "a dependent of a recorded resource"},
	{Name: "the roots live outside the environment", Edits: []mutationtest.Edit{
		{File: "record.go", From: "if !slices.Contains(b.Namespaces, namespace) {", To: "if !slices.Contains(b.Namespaces, namespace) && false {"}},
		CaughtBy: []string{"TestRootsOutsideTheEnvironmentAreRefused"},
		Cause:    "roots in"},
	{Name: "a root is Gone with a write pending in its namespace", Edits: []mutationtest.Edit{
		{File: "retire.go", From: "if a.Namespace == r.Namespace {\n\t\t\treturn d.mark(", To: "if a.Namespace == r.Namespace && false {\n\t\t\treturn d.mark("}},
		CaughtBy: []string{"TestRootIsNotGoneWhileAWriteIsPending"},
		Cause:    "is Gone with a write of a dependent pending"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
