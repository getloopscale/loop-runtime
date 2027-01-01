// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls. Each mutant breaks one guard of the production code, through a
// go test -overlay so no file changes, and runs the tests that name the guard: each of them
// must fail. A mutant they all survive means the guard is not exercised.

type edit struct{ file, from, to string }

type mutant struct {
	name  string
	edits []edit
	// caughtBy are the tests that must fail with the mutant.
	caughtBy []string
}

var mutants = []mutant{
	{"a duplicated finalizer cannot go with no attempt", []edit{{"webhook.go", "if len(left) == 0 || slices.ContainsFunc(left, func(f string) bool { return f != left[0] }) {", "if len(left) != 1 {"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a dry run of a removal with no attempt asks the record", []edit{{"webhook.go", "\tif req.DryRun != nil && *req.DryRun {\n\t\treturn resp\n\t}\n\tif !controller && releasesOnly(req)", "\tif !controller && releasesOnly(req)"}},
		[]string{"TestTheWriterRemovesAFinalizerWithNoAttemptOnlyOnADecisionOnRecord"}},
	{"a removal of a finalizer with no attempt passes without the record", []edit{{"webhook.go", "if why := cfg.releaseOnRecord(ctx, req); why != \"\" {", "if why := cfg.releaseOnRecord(ctx, req); why != \"\" && false {"}},
		[]string{"TestTheWriterRemovesAFinalizerWithNoAttemptOnlyOnADecisionOnRecord"}},
	{"a removal of several finalizers with no attempt is taken for one", []edit{{"webhook.go", "if len(left) == 0 || slices.ContainsFunc(left, func(f string) bool { return f != left[0] }) {", "if len(left) == 0 {"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"the finalizer of any RoleBinding is a hold's", []edit{{"webhook.go", "req.Name == HoldName && removed == HoldFinalizer", "removed == HoldFinalizer"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"any finalizer of the hold is its release", []edit{{"webhook.go", "req.Name == HoldName && removed == HoldFinalizer", "req.Name == HoldName"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a release not being deleted gives up its finalizer", []edit{{"webhook.go", "removed == loopruntimev1.EnvironmentReleaseFinalizer && beingDeleted(req)", "removed == loopruntimev1.EnvironmentReleaseFinalizer"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"any finalizer goes with no attempt", []edit{{"webhook.go", "\tif !hold && !release && !parameter {", "\tif false {"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a namespace with the cleanup label releases its hold without the record's mark", []edit{{"webhook.go", "\t\tif !slices.Contains(r.Cleanup, ns.Name) {", "\t\tif !slices.Contains(r.Cleanup, ns.Name) && false {"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a release in a cleanup namespace takes the cleanup branch", []edit{{"webhook.go", "if env := ns.Labels[CleanupLabel]; hold && env != \"\" {", "if env := ns.Labels[CleanupLabel]; env != \"\" {"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a namespace of no environment is read as one", []edit{{"webhook.go", "\tif env == \"\" {\n\t\treturn fmt.Sprintf(\"namespace %s belongs to no environment\"", "\tif false {\n\t\treturn fmt.Sprintf(\"namespace %s belongs to no environment\""}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a finalizer goes with no attempt before the record is drained", []edit{{"webhook.go", "\tif !r.Drained() {\n\t\treturn fmt.Sprintf(\"the record of %s is %s with %d pending", "\tif false {\n\t\treturn fmt.Sprintf(\"the record of %s is %s with %d pending"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a namespace created again under a recorded name takes its decision", []edit{{"webhook.go", "if !ok || marked != ns.UID {", "if !ok {"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a release's finalizer goes on the hold's release", []edit{{"webhook.go", "\t\tmarked, ok = r.DeletingUID(ns.Name)", "\t\tmarked, ok = r.ReleasedUID(ns.Name)"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"a namespace that cannot be read is taken as empty", []edit{{"webhook.go", "\tif err := cfg.Namespaces.Get(ctx, client.ObjectKey{Name: req.Namespace}, ns); err != nil {", "\tif err := cfg.Namespaces.Get(ctx, client.ObjectKey{Name: req.Namespace}, ns); err != nil && false {"}},
		[]string{"TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord"}},
	{"the audit takes a status event for an attempt of the object", []edit{{"evidence.go", "ev.Subresource != a.Subresource ||", "false ||"}},
		[]string{"TestAuditEvidenceOfAStatusAttemptIsOfTheStatus"}},
	{"a write of another subresource is admitted", []edit{{"webhook.go", "\tdefault:\n\t\treturn Attempt{}, fmt.Errorf(\"the barrier admits writes of objects and of their status", "\tcase \"scale\", \"approval\":\n\tdefault:\n\t\treturn Attempt{}, fmt.Errorf(\"the barrier admits writes of objects and of their status"}},
		[]string{"TestAttemptOfTakesTheStatusSubresourceOnly"}},
	{"a status write that is not an update is admitted", []edit{{"webhook.go", "if req.Operation != admissionv1.Update {\n\t\t\treturn Attempt{}, fmt.Errorf(\"the barrier admits updates of the status", "if false {\n\t\t\treturn Attempt{}, fmt.Errorf(\"the barrier admits updates of the status"}},
		[]string{"TestAttemptOfTakesTheStatusSubresourceOnly"}},
	{"a status attempt is recorded as one of the object", []edit{{"webhook.go", "\t\ta.Subresource = statusSubresource\n", "\t\t_ = statusSubresource\n"}},
		[]string{"TestAttemptOfTakesTheStatusSubresourceOnly"}},
	{"the audit of the object ends a status attempt", []edit{{"evidence.go", "ev.Subresource != a.Subresource ||", "ev.Subresource != \"\" ||"}},
		[]string{"TestAuditEvidenceOfAStatusAttemptIsOfTheStatus"}},
	{"an unresolved answer is dropped", []edit{{"writer.go", "\t\t\tout = append(out, r.evidence)\n", "\t\t\t_ = r\n"}},
		[]string{"TestUnresolvedReturnsOnlyTheWritesOwnAnswers"}},
	{"another request's status is taken for the write's answer", []edit{{"writer.go", "\t\tif r, ok := err.(*resolveError); ok {", "\t\tif ev, ok := FromAnswer(\"apply\", err); ok {\n\t\t\tout = append(out, ev)\n\t\t}\n\t\tif r, ok := err.(*resolveError); ok {"}},
		[]string{"TestUnresolvedReturnsOnlyTheWritesOwnAnswers"}},
	{"a hand back writes over an object its check refuses", []edit{{"apply.go", "\t\tif o.expect != nil {\n\t\t\tif err := o.expect(live); err != nil {\n\t\t\t\treturn fmt.Errorf(\"hand back", "\t\tif o.expect != nil && false {\n\t\t\tif err := o.expect(live); err != nil {\n\t\t\t\treturn fmt.Errorf(\"hand back"}},
		[]string{"TestHandBackRefusesWhatItsCheckRefuses"}},
	{"a field another manager owns is not told apart", []edit{{"apply.go", "\t\t\tif c.Type == metav1.CauseTypeFieldManagerConflict {", "\t\t\tif c.Type == metav1.CauseTypeFieldManagerConflict && false {"}},
		[]string{"TestApplyKeepsAnotherWritersField"}},
	{"a moved object is a field another manager owns", []edit{{"apply.go", "\treturn ErrApplyConflict\n}", "\treturn fmt.Errorf(\"%w: %w\", ErrApplyConflict, ErrFieldOwned)\n}"}},
		[]string{"TestApplyIsConditionalOnTheRename"}},
	{"an apply writes over an object its check refuses", []edit{{"apply.go", "\tif found && o.expect != nil {", "\tif found && o.expect != nil && false {"}},
		[]string{"TestApplyRefusesWhatItsCheckRefuses"}},
	{"a hand back goes on over an attempt its conflict left open", []edit{{"apply.go", "if apierrors.IsConflict(err) && !errors.As(err, &rerr) {", "if apierrors.IsConflict(err) && (!errors.As(err, &rerr) || true) {"}},
		[]string{"TestHandBackConflictWhoseResolutionFailsIsAnError"}},
	{"a lost create race drops its answer", []edit{{"apply.go", "\"%w: %s was created after the read: %w\", ErrApplyConflict", "\"%w: %s was created after the read: %v\", ErrApplyConflict"}},
		[]string{"TestApplyThatLosesACreateRaceKeepsItsAnswer"}},
	{"an apply goes ahead while an open attempt holds fields", []edit{{"apply.go", "if _, open := r.Pending[aid]; open {\n\t\t\t\t\treturn", "if _, open := r.Pending[aid]; open {\n\t\t\t\t\tcontinue\n\t\t\t\t}\n\t\t\t\tif false {\n\t\t\t\t\treturn"}},
		[]string{"TestApplyWaitsForAnOpenAttempt"}},
	{"the rename drops the stable manager's own entry", []edit{{"apply.go", "target := e.Manager == manager && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == subresource", "target := false"}},
		[]string{"TestHandBackMergesIntoTheStableEntry"}},
	{"an apply renames when the stable manager holds nothing", []edit{{"apply.go", "if slices.ContainsFunc(live.GetManagedFields(), stableEntry) {", "if true || slices.ContainsFunc(live.GetManagedFields(), stableEntry) {"}},
		[]string{"TestApplyWithoutAStableEntrySendsNoRename"}},
	{"an apply that stores nothing is sent", []edit{{"apply.go", "if err != nil || !changed {", "if err != nil || (!changed && false) {"}},
		[]string{"TestApplyOfWhatIsStoredSendsNothing"}},
	{"a hand back that moved every time is a conflict of the apply", []edit{{"apply.go", "return fmt.Errorf(\"%w: %s moved under each of %d hand backs\", ErrHandBackIncomplete,", "return fmt.Errorf(\"%w: %s moved under each of %d hand backs\", ErrApplyConflict,"}},
		[]string{"TestHandBackAfterAStoredApply"}},
	{"a hand back that stored goes on reading", []edit{{"apply.go", "\t\treturn nil\n\t}\n\treturn fmt.Errorf(\"%w: %s moved under each", "\t}\n\treturn fmt.Errorf(\"%w: %s moved under each"}},
		[]string{"TestHandBackAfterAStoredApply"}},
	{"a removal of finalizers by an attempt skips the record", []edit{{"webhook.go", "if !controller && releasesOnly(req) && !namesAttempt(req) {", "if !controller && releasesOnly(req) {"}},
		[]string{"TestApplyThatOnlyDropsAFinalizerGoesThroughTheRecord"}},
	{"a hand back of one attempt takes every resolved entry", []edit{{"apply.go", "(o.attempt != \"\" && id != o.attempt)", "false"}},
		[]string{"TestHandBackOfOneAttemptLeavesTheOthers"}},
	{"the apply does not hand its attempt's entry back", []edit{{"apply.go", "herr := w.HandBack(ctx, obj, stable, opts...)", "herr := error(nil)"}},
		[]string{"TestApplyReleasesWhatTheRevisionOmits"}},
	{"the rename leaves the stable entry where it is", []edit{{"apply.go", "entries, err := renamed(live.GetManagedFields(), stableEntry, manager, o.subresource)", "entries, err := renamed(live.GetManagedFields(), func(e metav1.ManagedFieldsEntry) bool { return false }, manager, o.subresource)"}},
		[]string{"TestApplyReleasesWhatTheRevisionOmits"}},
	{"the apply is not conditional on the rename", []edit{{"apply.go", "apply.SetResourceVersion(after)", "apply.SetResourceVersion(\"\"); _ = after"}},
		[]string{"TestApplyIsConditionalOnTheRename"}},
	{"a conflict of the rename is retried without a read", []edit{{"apply.go", "if _, err := w.Update(ctx, rename); err != nil {\n\t\t\tif apierrors.IsConflict(err) {", "if _, err := w.Update(ctx, rename); err != nil {\n\t\t\tif apierrors.IsConflict(err) {\n\t\t\t\tif now, _, rerr := w.read(ctx, obj); rerr == nil {\n\t\t\t\t\trename.SetResourceVersion(now.GetResourceVersion())\n\t\t\t\t\tif _, err := w.Update(ctx, rename); err == nil {\n\t\t\t\t\t\treturn w.Apply(ctx, obj, stable)\n\t\t\t\t\t}\n\t\t\t\t}"}},
		[]string{"TestApplyRenameIsConditionalOnTheRead"}},
	{"recovery leaves the entries of resolved attempts", []edit{{"apply.go", "_, open := r.Pending[id]\n\t\t\treturn !open", "_, open := r.Pending[id]\n\t\t\treturn !open && false"}},
		[]string{"TestRecoveryHandsBackWhatAStoppedProcessLeft"}},
	{"the system creators' registration is sent the exempt namespaces", []edit{{"webhook.go", "\t\t\tnotExemptCondition(exempt),\n", ""}},
		[]string{"TestSystemWebhookLeavesOutTheExemptNamespaces"}},
	{"a copy of the record shares the routes of its writes", []edit{{"record.go", "a.Routes = slices.Clone(a.Routes)", "a.Routes = a.Routes[:len(a.Routes):len(a.Routes)]"}},
		[]string{"TestExtraNeverWritesTheBarrierState"}},
	{"the barrier does not read the routes of a write", []edit{{"webhook.go", "if cfg.References != nil {", "if false && cfg.References != nil {"}},
		[]string{"TestRouteWritesCarryTheirServices"}},
	{"a copy of the record shares the owners of its writes", []edit{{"record.go", "a.Owners = slices.Clone(a.Owners)", "a.Owners = a.Owners[:len(a.Owners):len(a.Owners)]"}},
		[]string{"TestExtraNeverWritesTheBarrierState"}},
	{"a controller's update that adds an owner passes", []edit{{"webhook.go", "if !known {\n\t\t\treturn true", "if !known && false {\n\t\t\treturn true"}},
		[]string{"TestControllerWriteThatAddsNoDependentPasses"}},
	{"a deletion is not evidence", []edit{{"webhook.go", "if cfg.Evidence == nil || (req.DryRun != nil && *req.DryRun) {", "if true {"}},
		[]string{"TestDeletionOfTheObjectEndsItsCreate"}},
	{"a controller's writes pass the barrier", []edit{{"webhook.go",
		"controller := slices.Contains(cfg.Controllers, req.UserInfo.Username)", "controller := false && slices.Contains(cfg.Controllers, req.UserInfo.Username)"}},
		[]string{"TestControllerWritesAreFencedInEnvironments"}},
	{"a system creator's CREATEs pass the barrier", []edit{{"webhook.go",
		"system := !controller && req.UserInfo.Username != cfg.Writer && slices.Contains(cfg.System, req.UserInfo.Username)",
		"system := false && !controller && req.UserInfo.Username != cfg.Writer && slices.Contains(cfg.System, req.UserInfo.Username)"}},
		[]string{"TestSystemCreatorWritesAreFencedInEnvironments"}},
	{"a system creator is refused outside the environments", []edit{{"webhook.go", "case !ok && (controller || system):", "case !ok && controller:"}},
		[]string{"TestSystemCreatorWritesOutsideTheEnvironmentsPass"}},
	{"the system creators' registration selects every resource", []edit{{"webhook.go",
		`Resources: []string{"serviceaccounts", "configmaps"}, Scope: &namespaced},
		}},
		MatchConditions:`,
		`Resources: []string{"*"}, Scope: &namespaced},
		}},
		MatchConditions:`}},
		[]string{"TestSystemCreatorWritesOutsideTheEnvironmentsPass"}},
	{"the system creators' registration selects only the namespaces labeled now", []edit{{"webhook.go",
		`Resources: []string{"serviceaccounts", "configmaps"}, Scope: &namespaced},
		}},
		MatchConditions:`,
		`Resources: []string{"serviceaccounts", "configmaps"}, Scope: &namespaced},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{EnvironmentLabel: "x"}},
		MatchConditions:`}},
		[]string{"TestSystemWebhookSelectsEveryNamespace"}},
	{"a system creator's attempt is looked up under the controllers' annotation", []edit{{"record.go", "\tif a.System {\n\t\treturn SystemAuditAnnotation(a.ID)", "\tif false {\n\t\treturn SystemAuditAnnotation(a.ID)"}},
		[]string{"TestDuplicateSystemCreateEndsOnTheAuditLog"}},
	{"the system creators' registration leaves out ServiceAccounts", []edit{{"webhook.go",
		`Resources: []string{"serviceaccounts", "configmaps"}, Scope: &namespaced},
		}},
		MatchConditions:`,
		`Resources: []string{"configmaps"}, Scope: &namespaced},
		}},
		MatchConditions:`}},
		[]string{"TestDuplicateSystemCreateEndsOnTheAuditLog"}},
	{"a system creator may also be a controller", []edit{{"webhook.go", "if u == cfg.Writer || slices.Contains(cfg.Controllers, u) {", "if u == cfg.Writer {"}},
		[]string{"TestHandlerRefusesAUserThatIsBothControllerAndSystem"}},
	{"the cleanup admission is sent no CREATE", []edit{{"cleanup.go",
		"return []admissionregistrationv1.ValidatingWebhook{namespaces, labels, objects, creates, finalizers}",
		"_ = creates\n\treturn []admissionregistrationv1.ValidatingWebhook{namespaces, labels, objects, finalizers}"}},
		[]string{"TestCleanupCreatesAreSentByOneRegistrationWhateverTheCacheShows", "TestCleanupCreatesAreRefusedButEventsAndExemptNamespaces", "TestSystemCreatorsAreRefusedOnlyInANamespaceMarkedForCleanup"}},
	{"the CREATEs are sent as the cache shows the cleanup label", []edit{{"cleanup.go", "\tshort := int32(3)", "\tcreates.NamespaceSelector = marked\n\tshort := int32(3)"}},
		[]string{"TestCleanupCreatesAreSentByOneRegistrationWhateverTheCacheShows"}},
	{"the CREATEs are sent as the cache shows the environment's label", []edit{{"cleanup.go", "\tshort := int32(3)",
		"\tcreates.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: EnvironmentLabel, Operator: metav1.LabelSelectorOpExists}}}\n\tshort := int32(3)"}},
		[]string{"TestCleanupCreatesAreSentByOneRegistrationWhateverTheCacheShows"}},
	{"a second registration sends the CREATEs in a namespace the cache shows marked", []edit{{"cleanup.go",
		"objects := hook(\"objects\", []admissionregistrationv1.OperationType{update},", "objects := hook(\"objects\", []admissionregistrationv1.OperationType{create, update},"}},
		[]string{"TestCleanupCreatesAreSentByOneRegistrationWhateverTheCacheShows"}},
	{"the CREATEs registration fails open", []edit{{"cleanup.go", "\tshort := int32(3)", "\tignore := admissionregistrationv1.Ignore\n\tcreates.FailurePolicy = &ignore\n\tshort := int32(3)"}},
		[]string{"TestCleanupCreatesAreSentByOneRegistrationWhateverTheCacheShows"}},
	{"the CREATEs registration waits long", []edit{{"cleanup.go", "\tshort := int32(3)", "\tshort := int32(10)"}},
		[]string{"TestCleanupCreatesAreSentByOneRegistrationWhateverTheCacheShows"}},
	{"a resource named events in any group is left out", []edit{{"cleanup.go",
		"const notAnEventCEL = \"!(request.resource.resource == 'events' && (request.resource.group == '' || request.resource.group == 'events.k8s.io'))\"",
		"const notAnEventCEL = \"request.resource.resource != 'events'\""}},
		[]string{"TestCleanupCreatesAreRefusedButEventsAndExemptNamespaces"}},
	{"Events are sent", []edit{{"cleanup.go",
		"const notAnEventCEL = \"!(request.resource.resource == 'events' && (request.resource.group == '' || request.resource.group == 'events.k8s.io'))\"",
		"const notAnEventCEL = \"true\""}},
		[]string{"TestCleanupCreatesAreRefusedButEventsAndExemptNamespaces"}},
	{"the CREATEs in the exempt namespaces are sent", []edit{{"cleanup.go",
		"Expression: fmt.Sprintf(\"!(request.namespace in [%s])\", strings.Join(names, \", \"))}\n",
		"Expression: fmt.Sprintf(\"true || %q != ''\", strings.Join(names, \", \"))}\n"}},
		[]string{"TestCleanupCreatesAreRefusedButEventsAndExemptNamespaces", "TestTheBarrierServersNamespaceIsExempt"}},
	{"the barrier server's own namespace is not exempt", []edit{{"cleanup.go",
		"out := append(append(slices.Clone(ClusterNamespaces), server), extra...)", "out := append(slices.Clone(ClusterNamespaces), extra...)"}},
		[]string{"TestTheBarrierServersNamespaceIsExempt"}},
	{"an environment may own an exempt namespace", []edit{{"record.go", "if slices.Contains(s.Exempt, ns) {", "if slices.Contains(s.Exempt, ns) && false {"}},
		[]string{"TestAnExemptNamespaceIsNeverAnEnvironmentNamespace"}},
	{"a store opens records without the exempt namespaces", []edit{{"record.go", "if len(s.Exempt) == 0 {", "if len(s.Exempt) < 0 {"}},
		[]string{"TestStoreOpensNoRecordWithoutTheExemptNamespaces"}},
	{"the owners of a write are not recorded", []edit{{"record.go", "r.Pending[a.ID] = a\n\t\tres :=", "a.Owners = nil\n\t\tr.Pending[a.ID] = a\n\t\tres :="}},
		[]string{"TestControllerWritesAreFencedInEnvironments"}},
	{"a controller is refused outside the environments", []edit{{"webhook.go", "case !ok && (controller || system):", "case !ok && false:"}},
		[]string{"TestControllerWritesAreFencedInEnvironments"}},
	{"an environment may hold the platform namespace", []edit{{"record.go",
		"if slices.Contains(namespaces, s.Namespace) {", "if slices.Contains(namespaces, s.Namespace) && false {"}},
		[]string{"TestPlatformNamespaceIsNeverAnEnvironmentNamespace"}},
	{"a 5xx is a definite answer", []edit{{"evidence.go",
		"return (code >= 200 && code < 300) || (code >= 400 && code < 500 && code != 408)", "return code >= 200"}},
		[]string{"TestTimeoutIsNotProof", "TestAuditEvidenceNeedsOneDefiniteEndOfThisAttempt"}},
	{"absence of the object proves a CREATE", []edit{{"evidence.go",
		`if live == nil || a.UID == "" || live.GetUID() != a.UID {`, `if live != nil && live.GetUID() != a.UID {`},
		{"evidence.go", "ev.Kind, ev.UID = EvidenceStoredUID, live.GetUID()", "ev.Kind, ev.UID = EvidenceStoredUID, a.UID"}},
		[]string{"TestAbsenceReadBeforeStorageIsNotProof", "TestResolutionNeedsDeliveredEvidence", "TestLostAnswerEndsOnTheAuditLog"}},
	{"any object of the name proves a CREATE", []edit{{"evidence.go",
		`if live == nil || a.UID == "" || live.GetUID() != a.UID {`, `if live == nil || a.UID == "" {`},
		{"evidence.go", "ev.Kind, ev.UID = EvidenceStoredUID, live.GetUID()", "ev.Kind, ev.UID = EvidenceStoredUID, a.UID"}},
		[]string{"TestCreateOfAnotherObjectWithTheSameNameIsNotEvidence"}},
	{"the object's own UID proves an update", []edit{{"evidence.go",
		"if !e.Gone && e.UID == a.UID && e.ResourceVersion == a.ResourceVersion {", "if !e.Gone && e.UID != a.UID {"}},
		[]string{"TestPreexistingUIDNeverProvesAnUpdate", "TestNotFoundThroughAnotherVersionIsNotAbsence"}},
	{"a stored request the barrier did not name proves an attempt", []edit{{"evidence.go",
		"if (end.Code < 300 || a.Controller) && end.Annotations[annotation] != a.ID {", "if _ = annotation; false {"}},
		[]string{"TestAuditEvidenceNeedsOneDefiniteEndOfThisAttempt"}},
	{"the file audit source finds nothing", []edit{{"auditlog.go", "\t\tif keep(ev) {", "\t\tif false && keep(ev) {"}},
		[]string{"TestLostAnswerEndsOnTheAuditLog", "TestAuditFileFindsTheEventsOfARequest"}},
	{"the audit log drops the events of an annotated request", []edit{{"auditlog.go", "events = append(events, of...)", "_ = of"}},
		[]string{"TestDuplicateControllerCreateEndsOnTheAuditLog", "TestAuditFileFindsTheEventsOfARequest"}},
	{"an unreadable audit line reads as no event", []edit{{"auditlog.go", "\t\t\treturn nil, fmt.Errorf(\"%s: %w\", path, err)", "\t\t\tcontinue"}},
		[]string{"TestAuditFileFailsClosed"}},
	{"the rotated audit logs are not read", []edit{{"auditlog.go", "for _, path := range append(rotated, f.Path) {", "for _, path := range []string{f.Path} {"}},
		[]string{"TestAuditFileReadsTheRotatedFiles"}},
	{"an impersonated request is taken for the impersonator's", []edit{{"auditlog.go", "\t\tuser = r.ImpersonatedUser.Username", "\t\t_ = r.ImpersonatedUser.Username"}},
		[]string{"TestAuditEventOfAnImpersonatedRequestIsTheImpersonatedUsers"}},
	{"a gone namespace with a hold left is not created again", []edit{{"absence.go", "if _, err := w.Create(ctx, again); err != nil {", "if _, err := w, error(nil); err != nil {"}},
		[]string{"TestHoldStoredAfterItsNamespaceIsGoneDoesNotBlockTheEnd"}},
	{"the namespace is created again with the environment's label", []edit{{"absence.go", "Labels: map[string]string{CleanupLabel: environment}}}", "Labels: map[string]string{CleanupLabel: environment, EnvironmentLabel: environment}}}"}},
		[]string{"TestHoldStoredAfterItsNamespaceIsGoneDoesNotBlockTheEnd"}},
	{"the cleanup admission takes a namespace with the environment's label", []edit{{"cleanup.go", "if env, ok := ns.Metadata.Labels[EnvironmentLabel]; ok {", "if env, ok := ns.Metadata.Labels[EnvironmentLabel]; ok && false {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"the cleanup CREATE does not check the record", []edit{{"record.go", "if err := r.cleanable(environment, a.Name); err != nil {", "if err := error(nil); err != nil {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"the cleanup CREATE takes a namespace not marked for cleanup", []edit{{"record.go", "if !slices.Contains(r.Cleanup, a.Name) {", "if !slices.Contains(r.Cleanup, a.Name) && false {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"the cleanup DELETE does not check the record", []edit{{"cleanup.go", "if err := r.cleanable(environment, req.Name); err != nil {", "if err := error(nil); err != nil {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"the cleanup DELETE takes a namespace not marked for cleanup", []edit{{"cleanup.go", "if !slices.Contains(r.Cleanup, req.Name) {", "if !slices.Contains(r.Cleanup, req.Name) && false {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"a cleanup goes on the record of an open environment", []edit{{"record.go", "func (r Record) cleanable(environment, namespace string) error {\n\tif !r.Drained() {", "func (r Record) cleanable(environment, namespace string) error {\n\tif false {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"a hold left under a released gone name is taken for absent", []edit{{"absence.go", "return Absence{}, fmt.Errorf(\"read the hold of the gone namespace %s: %w\", name, err)\n\t\t\t\t}\n\t\t\t\treturn Absence{}, v.collectGone(ctx, writes, environment, name)", "return Absence{}, fmt.Errorf(\"read the hold of the gone namespace %s: %w\", name, err)\n\t\t\t\t}\n\t\t\t\tcontinue"}},
		[]string{"TestHoldOrphanedAfterItsReleaseIsCollected"}},
	{"the hold of a namespace created again after the release is kept", []edit{{"absence.go", "\tif err := v.releaseLeft(ctx, name, ns.UID); err != nil {", "\tif err := error(nil); err != nil {"}},
		[]string{"TestHoldOrphanedAfterItsReleaseIsCollected"}},
	{"a hold the namespace controller has not deleted is taken for proof", []edit{{"absence.go", "\t\tif hold.DeletionTimestamp.IsZero() {", "\t\tif false {"}},
		[]string{"TestHoldTheNamespaceControllerHasNotDeletedIsNoProof"}},
	{"a hold kept by another finalizer is taken for gone", []edit{{"absence.go", "\t\tif len(hold.Finalizers) > 0 {", "\t\tif false {"}},
		[]string{"TestHoldKeptByAFinalizerAfterItsReleaseIsNoProof"}},
	{"a hold with another finalizer is the operator's", []edit{{"hold.go", "!slices.Equal(rb.Finalizers, []string{HoldFinalizer})", "!slices.Contains(rb.Finalizers, HoldFinalizer)"}},
		[]string{"TestHoldWithAnotherFinalizerIsNoProof"}},
	{"the cleanup CREATE is admitted without going on record", []edit{{"record.go", "r.Pending[a.ID] = a\n\t\treturn true, nil", "_ = a\n\t\treturn false, nil"}},
		[]string{"TestCleanupCreateInFlightKeepsTheEnvironmentFromEnding", "TestCleanupCreateWithoutAnAnswerIsResolvedByAReadOfTheNamespace"}},
	{"the cleanup admission only reads the record", []edit{{"cleanup.go", "if err := a.Record.AdmitCleanup(ctx, environment, attempt); err != nil {", "if r, err := a.Record.Get(ctx, environment); err != nil || r.cleanable(environment, req.Name) != nil {"}},
		[]string{"TestCleanupCreateInFlightKeepsTheEnvironmentFromEnding"}},
	{"the proof takes the record as it is read last", []edit{{"absence.go", "\tif r.version != read {", "\tif false {"}},
		[]string{"TestCleanupCreateDuringAProofRefusesIt"}},
	{"the cleanup CREATE is not named in the audit log", []edit{{"cleanup.go", "allow.AuditAnnotations = map[string]string{auditAnnotationKey: attempt.ID}", "_ = attempt.ID"}},
		[]string{"TestCleanupCreateWithoutAnAnswerEndsOnTheAuditLog"}},
	{"a dry run of the cleanup CREATE goes on record", []edit{{"cleanup.go", "if req.Operation == admissionv1.Create && (req.DryRun == nil || !*req.DryRun) {", "if req.Operation == admissionv1.Create {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"the cleanup release does not check the namespace UID", []edit{{"absence.go", "\tif again.UID != uid {", "\tif false {"}},
		[]string{"TestCleanupReleaseKeepsTheHoldOfANamespaceCreatedAgain"}},
	{"a namespace created again for cleanup takes writes", []edit{{"cleanup.go", "if req.Operation == admissionv1.Update && releasesOnly(req) {", "if true {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"a status write adds a finalizer in a namespace created again for cleanup", []edit{{"cleanup.go", `Resources: []string{"*/*"}, Scope: &namespaced})`, `Resources: []string{"*"}, Scope: &namespaced})`}},
		[]string{"TestCleanupNamespacesTakeNoNewFinalizer"}},
	{"a finalizer held once more is no addition", []edit{{"cleanup.go", `"object.metadata.finalizers.exists(f, size(object.metadata.finalizers.filter(x, x == f)) > "+`, `"object.metadata.finalizers.exists(f, 1 > "+`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes", "TestCleanupNamespacesTakeNoNewFinalizer"}},
	{"a first finalizer is no addition", []edit{{"cleanup.go", `"(!has(oldObject.metadata) || !has(oldObject.metadata.finalizers) || "+`, `"(!has(oldObject.metadata) || !has(oldObject.metadata.finalizers) ? false : "+`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes", "TestCleanupNamespacesTakeNoNewFinalizer"}},
	{"an ordinary UPDATE is not sent to the finalizers registration", []edit{{"cleanup.go", `{Name: "adds-a-finalizer", Expression: addsAFinalizerCEL}`, `{Name: "adds-a-finalizer", Expression: "has(request.subResource) && " + addsAFinalizerCEL}`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"a shorter list of finalizers is a removal", []edit{{"cleanup.go", `"object.metadata.finalizers != oldObject.metadata.finalizers : "+`, `"object.metadata.finalizers != oldObject.metadata.finalizers : size(object.metadata.finalizers) < size(oldObject.metadata.finalizers) ? false : "+`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"long lists of finalizers are not compared", []edit{{"cleanup.go", `"object.metadata.finalizers != oldObject.metadata.finalizers : "+`, `"false : "+`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"long lists of finalizers are counted", []edit{{"cleanup.go", "const finalizersExactBound = 32", "const finalizersExactBound = 100000"}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"the finalizers registration is sent one group", []edit{{"cleanup.go", `APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*/*"}`, `APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"*/*"}`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes", "TestCleanupNamespacesTakeNoNewFinalizer"}},
	{"the finalizers registration is sent one version", []edit{{"cleanup.go", `APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*/*"}`, `APIGroups: []string{"*"}, APIVersions: []string{"v1"}, Resources: []string{"*/*"}`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"the handler refuses a subresource write that adds no finalizer", []edit{{"cleanup.go", `req.SubResource != "" && !addsFinalizer(req)`, `req.SubResource != "" && !addsFinalizer(req) && false`}},
		[]string{"TestCleanupAdmissionRefusesASubresourceWriteOnlyWhenItAddsAFinalizer"}},
	{"a finalizer is not counted", []edit{{"webhook.go", "\t\theld[f]--\n", "\t\t_ = held\n"}},
		[]string{"TestCleanupAdmissionRefusesASubresourceWriteOnlyWhenItAddsAFinalizer", "TestReleasesOnlyTakesOnlyARemovalOfFinalizers"}},
	{"the old list of finalizers is counted whatever its length", []edit{{"cleanup.go", `"(size(object.metadata.finalizers) > %[1]d || size(oldObject.metadata.finalizers) > %[1]d ? "+`, `"(size(object.metadata.finalizers) > %[1]d ? "+`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"the new list of finalizers is counted whatever its length", []edit{{"cleanup.go", `"(size(object.metadata.finalizers) > %[1]d || size(oldObject.metadata.finalizers) > %[1]d ? "+`, `"(size(oldObject.metadata.finalizers) > %[1]d ? "+`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"a long list of finalizers that shrinks is a removal", []edit{{"cleanup.go", `"object.metadata.finalizers != oldObject.metadata.finalizers : "+`, `"(size(object.metadata.finalizers) < size(oldObject.metadata.finalizers) ? false : object.metadata.finalizers != oldObject.metadata.finalizers) : "+`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"a long list of finalizers is always sent", []edit{{"cleanup.go", `"object.metadata.finalizers != oldObject.metadata.finalizers : "+`, `"true : "+`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"a review is read only to 8 MiB", []edit{{"webhook.go", "const maxReview = 2*6*(3<<20) + 1<<20", "const maxReview = 8 << 20"}},
		[]string{"TestCleanupAdmissionReadsTheLargestReviewTheAPIServerSends"}},
	{"only a status write adds a finalizer", []edit{{"cleanup.go", `{Name: "adds-a-finalizer", Expression: addsAFinalizerCEL}`, `{Name: "adds-a-finalizer", Expression: addsAFinalizerCEL + " && request.subResource == 'status'"}`}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"the finalizers registration is sent the exempt namespaces", []edit{{"cleanup.go", "finalizers.MatchConditions = []admissionregistrationv1.MatchCondition{notExempt, ", "finalizers.MatchConditions = []admissionregistrationv1.MatchCondition{"}},
		[]string{"TestFinalizerConditionsDecideOnWhatTheUpdateDoes"}},
	{"the finalizer registration reads the cleanup label from the cache", []edit{{"cleanup.go", "\tfinalizers.TimeoutSeconds = &short\n", "\tfinalizers.TimeoutSeconds = &short\n\tfinalizers.NamespaceSelector = marked\n"}},
		[]string{"TestCleanupFinalizerAdditionsAreSentWhateverTheCacheShows"}},
	{"the cleanup label can change", []edit{{"cleanup.go", "if now, ok := after.Metadata.Labels[CleanupLabel]; !ok || now != old {", "if now, ok := after.Metadata.Labels[CleanupLabel]; false && (!ok || now != old) {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"a namespace created again for cleanup takes the environment's label", []edit{{"cleanup.go", "\tif _, ok := after.Metadata.Labels[EnvironmentLabel]; ok {", "\tif _, ok := after.Metadata.Labels[EnvironmentLabel]; ok && false {"}},
		[]string{"TestOperatorCreatesOnlyANamespaceMarkedForCleanup"}},
	{"a controller's attempt is looked up as an Audit-ID", []edit{{"writer.go", "if a.Controller {\n\t\t\t\tevents, err = w.Audit.Annotated(", "if false {\n\t\t\t\tevents, err = w.Audit.Annotated("}},
		[]string{"TestDuplicateControllerCreateEndsOnTheAuditLog", "TestControllerCreateWhoseDeletionWasMissedEndsOnTheAuditLog"}},
	{"the webhook names every controller's attempt under one key", []edit{{"webhook.go", "key = controllerAuditKey(a.ID)", "key = auditAnnotationKey"}},
		[]string{"TestDuplicateControllerCreateEndsOnTheAuditLog", "TestApplyThatLosesTheRaceForItsNameEndsBothAttempts"}},
	{"a controller's refused request need not name the attempt", []edit{{"evidence.go", "if (end.Code < 300 || a.Controller) && end.Annotations[annotation] != a.ID {", "if end.Code < 300 && end.Annotations[annotation] != a.ID {"}},
		[]string{"TestControllerAuditEvidenceNeedsTheRequestThatNamesIt"}},
	{"the events of two requests end a controller's attempt", []edit{{"evidence.go", "if ev.AuditID != auditID {", "if ev.AuditID != auditID && !a.Controller {"}},
		[]string{"TestControllerAuditEvidenceNeedsTheRequestThatNamesIt"}},
	{"a controller's apply is not taken for its CREATE", []edit{{"evidence.go", `VerbCreate: {"create", "patch", "update"}`, `VerbCreate: {"create"}`}},
		[]string{"TestApplyThatLosesTheRaceForItsNameEndsBothAttempts", "TestControllerAuditEvidenceNeedsTheRequestThatNamesIt"}},
	{"an update of a controller is not named under its own key", []edit{{"webhook.go", "\tif controller || system {\n\t\tkey = controllerAuditKey(a.ID)", "\tif (controller || system) && a.Verb == VerbCreate {\n\t\tkey = controllerAuditKey(a.ID)"}},
		[]string{"TestApplyThatLosesTheRaceForItsNameEndsBothAttempts"}},
	{"any name ends a controller's CREATE", []edit{{"evidence.go", "named := ev.Name == a.Name || unnamed", "named := a.Controller || ev.Name == a.Name || unnamed"}},
		[]string{"TestControllerAuditEvidenceNeedsTheRequestThatNamesIt"}},
	{"a controller's update of no name matches", []edit{{"evidence.go", "unnamed := ev.Name == \"\" && a.Verb == VerbCreate && ", "unnamed := ev.Name == \"\" && "}},
		[]string{"TestControllerAuditEvidenceNeedsTheRequestThatNamesIt"}},
	{"any verb ends a controller's CREATE", []edit{{"evidence.go", "verbOK := false\n", "verbOK := a.Controller\n"}},
		[]string{"TestControllerAuditEvidenceNeedsTheRequestThatNamesIt"}},
	{"any value under the attempt's key ends it", []edit{{"evidence.go", "end.Annotations[annotation] != a.ID {", "end.Annotations[annotation] == \"\" {"}},
		[]string{"TestControllerAuditEvidenceNeedsTheRequestThatNamesIt"}},
	{"a controller's UID is not checked for its annotation key", []edit{{"webhook.go", "if errs := validation.IsQualifiedName(ControllerAuditAnnotation(string(req.UID))); len(errs) > 0 {", "if errs := validation.IsQualifiedName(ControllerAuditAnnotation(string(req.UID))); false {"}},
		[]string{"TestControllerAttemptNeedsAUIDThatMakesAnAnnotationKey"}},
	{"the record is written unconditionally", []edit{{"record.go",
		"ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: Name(environment), ResourceVersion: r.version},",
		"ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: Name(environment)},"}},
		[]string{"TestAdmissionAfterCloseIsRefused", "TestResolutionLosesToAConcurrentAdmission"}},
	{"a closed environment admits", []edit{{"record.go", "if r.Phase != PhaseOpen {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s\", ErrClosed",
		"if false {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s\", ErrClosed"}},
		[]string{"TestAdmissionAfterCloseIsRefused", "TestEvidenceOfAnotherAttemptNeverEndsAPendingCreate"}},
	{"an older generation is admitted", []edit{{"record.go", "if !a.Controller && a.Generation != r.Generation {", "if false {"}},
		[]string{"TestAttemptOfAnOlderGenerationIsRefused"}},
	{"the deletion does not wait for pending writes", []edit{{"absence.go", "if !r.Drained() {", "if r.Phase == PhaseOpen {"}},
		[]string{"TestDeletionWaitsForEveryPendingWrite", "TestResolutionNeedsDeliveredEvidence"}},
	{"an update without a precondition is sent", []edit{{"writer.go", `if err != nil || rv == 0 || obj.GetUID() == "" {`, `if _, _ = rv, err; obj.GetUID() == "" {`}},
		[]string{"TestUpdateWithoutAPreconditionIsNeverSent"}},
	{"the object is read through the preferred version, and a 404 is absence", []edit{
		{"writer.go", "gvr := schema.GroupVersionResource{Group: a.Group, Version: a.Version, Resource: a.Resource}",
			"gvr, _ := w.Client.RESTMapper().ResourceFor(schema.GroupVersionResource{Group: a.Group, Resource: a.Resource})"},
		{"writer.go", "if apierrors.IsNotFound(err) {\n\t\treturn observation{unknown:", "if apierrors.IsNotFound(err) {\n\t\treturn observation{}, nil\n\t\treturn observation{unknown:"}},
		[]string{"TestNotFoundThroughAnotherVersionIsNotAbsence"}},
	// The listing the writer made before: a controller-runtime list of the object's kind with
	// "List" appended, which maps to whatever resource holds that kind.
	{"the listing derives its kind from the object's", []edit{
		{"writer.go", `metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"`, `metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"`},
		{"writer.go", `list, err := w.Dynamic.Resource(gvr).Namespace(a.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", a.Name).String(),
	})`, `_, _ = metav1.ListOptions{}, fields.Everything()
	gvk, err := w.Client.RESTMapper().KindFor(gvr)
	if err != nil {
		return observation{}, err
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	err = w.Client.List(ctx, list, client.InNamespace(a.Namespace), client.MatchingFields{"metadata.name": a.Name})`}},
		[]string{"TestListingReadsTheResourceOfTheAttempt"}},
	{"evidence of another attempt of the environment ends a pending one", []edit{{"record.go",
		"a, ok := r.Pending[ev.Attempt]\n\t\tif !ok {",
		"a, ok := r.Pending[ev.Attempt]\n\t\tfor id, p := range r.Pending {\n\t\t\tif !ok {\n\t\t\t\ta, ok, ev.Attempt = p, true, id\n\t\t\t}\n\t\t}\n\t\tif !ok {"}},
		[]string{"TestEvidenceOfAnotherAttemptNeverEndsAPendingCreate"}},
	{"the attempt is taken from the object", []edit{
		{"webhook.go", "if err != nil {\n\t\treturn Attempt{}, fmt.Errorf(\"a write of the operator must name its attempt", "if err != nil && false {\n\t\treturn Attempt{}, fmt.Errorf(\"a write of the operator must name its attempt"},
		{"webhook.go", "a.ID, a.Generation = id, gen", "a.Generation, _, _ = 1, id, gen"},
		{"webhook.go", "Writer: req.UserInfo.Username,", `Writer: req.UserInfo.Username, ID: obj.Metadata.Annotations["runtime.getloopscale.com/attempt"],`}},
		[]string{"TestAttemptIdentityComesFromTheRequest"}},
	{"the operator's events are fenced", []edit{{"webhook.go",
		"{Name: \"not-an-event\", Expression: notAnEventCEL}, ", ""}},
		[]string{"TestTheOperatorsEventsPassTheFence"}},
	{"a write outside the environment's namespaces is admitted", []edit{{"record.go", "if !slices.Contains(r.Namespaces, a.Namespace) {", "if false {"}},
		[]string{"TestAttemptOutsideTheEnvironmentIsRefused"}},
	{"the deletion takes a proof of an older record", []edit{{"record.go", "if r.version != proof.version {", "if false {"}},
		[]string{"TestDeletionNeedsAProofOfThisRecord"}},
	{"a namespace without its hold is listed", []edit{{"absence.go", `return Absence{}, fmt.Errorf("%w: %w: namespace %s has no hold", ErrNotAbsent, ErrNotHeld, name)`, "continue"}},
		[]string{"TestUnheldNamespaceIsNoProof"}},
	{"the release is not put on record", []edit{{"absence.go", "if read, err = writes.markReleasedAt(ctx, environment, name, ns.UID, read); err != nil {", "if err = error(nil); err != nil {"}},
		[]string{"TestHoldIsReleasedOnlyAfterTheDrainAndAnEmptyListing"}},
	{"an existing hold of someone else is kept", []edit{{"hold.go", "if !slices.Equal(rb.Subjects, []rbacv1.Subject{operator}) {", "if false && !slices.Equal(rb.Subjects, []rbacv1.Subject{operator}) {"}},
		[]string{"TestHoldOfSomeoneElseIsNotKept"}},
	{"the hold is taken for the namespace's without reading the namespace again", []edit{{"absence.go", "if again.UID != ns.UID {", "if false && again.UID != ns.UID {"}},
		[]string{"TestReleaseIsNotCompletedOnTheHoldOfANamespaceCreatedAgain"}},
	{"a release on record is taken for any namespace of its name", []edit{{"absence.go", "case released && releasedUID != ns.UID:", "case released && releasedUID != ns.UID && false:"}},
		[]string{"TestReleaseOfAGoneNamespaceDoesNotReleaseOneRecreatedUnderItsName"}},
	{"a release on record is not completed", []edit{{"absence.go", "if err := v.release(ctx, hold); err != nil {", "if err := error(nil); released && err != nil {"}},
		[]string{"TestReleaseOnRecordIsCompleted"}},
	{"the closed barrier admits any update of the operator", []edit{{"webhook.go", "if !controller && releasesOnly(req) && !namesAttempt(req) {", "if !controller && req.Operation == admissionv1.Update {"}},
		[]string{"TestClosedBarrierAdmitsOnlyTheRelease"}},
	{"a write in a namespace not marked is refused, one in a marked namespace admitted", []edit{{"cleanup.go", "if _, marked := ns.Labels[CleanupLabel]; !marked {\n\t\t\treturn allow", "if _, marked := ns.Labels[CleanupLabel]; marked {\n\t\t\treturn allow"}},
		[]string{"TestSystemCreatorsAreRefusedOnlyInANamespaceMarkedForCleanup"}},
	{"the namespace of a write is not read", []edit{{"cleanup.go", "if err := a.Namespaces.Get(ctx, client.ObjectKey{Name: req.Namespace}, ns); err != nil {", "if err := error(nil); err != nil {"}},
		[]string{"TestWritesAreDecidedOnTheNamespaceTheReaderReturns", "TestSystemCreatorsAreRefusedOnlyInANamespaceMarkedForCleanup"}},
	{"a write whose namespace is unreadable is admitted", []edit{{"cleanup.go", "return deny(req, fmt.Sprintf(\"read namespace %s: %v\", req.Namespace, err))", "return allow"}},
		[]string{"TestWriteIsRefusedWhenItsNamespaceCannotBeRead"}},
	{"a refusal in a namespace marked for cleanup is not reported", []edit{{"cleanup.go", "a.Refused(req.UserInfo.Username, req.Namespace)", "_ = req.UserInfo.Username"}},
		[]string{"TestSystemCreatorsAreRefusedOnlyInANamespaceMarkedForCleanup"}},
	{"the cleanup label can be added to a namespace", []edit{{"cleanup.go", "if _, added := after.Metadata.Labels[CleanupLabel]; added {", "if _, added := after.Metadata.Labels[CleanupLabel]; added && false {"}},
		[]string{"TestCleanupLabelIsNeverAddedOrRemoved"}},
	{"the cleanup label can be removed from a namespace", []edit{{"cleanup.go", "if now, ok := after.Metadata.Labels[CleanupLabel]; !ok || now != old {", "if now, ok := after.Metadata.Labels[CleanupLabel]; ok && now != old {"}},
		[]string{"TestCleanupLabelIsNeverAddedOrRemoved"}},
	{"an update that changes more than the finalizers is a release", []edit{{"webhook.go", "return equality.Semantic.DeepEqual(before.Object, after.Object)", "return true || equality.Semantic.DeepEqual(before.Object, after.Object)"}},
		[]string{"TestClosedBarrierAdmitsOnlyTheRelease"}},
	{"an extra key overwrites the barrier's own", []edit{{"record.go", "if ownKey(k) {\n\t\t\treturn \"\", fmt.Errorf(\"barrier: extra key", "if false {\n\t\t\treturn \"\", fmt.Errorf(\"barrier: extra key"}},
		[]string{"TestExtraNeverWritesTheBarrierState"}},
	{"the extra keys' decision edits the record it is shown", []edit{{"record.go", "write, err := decide(r.copy(), extra)", "write, err := decide(*r, extra)"}},
		[]string{"TestExtraNeverWritesTheBarrierState"}},
	{"the extra keys are committed with the caller's record", []edit{{"record.go", "r.Extra = maps.Clone(extra)\n\treturn s.write(ctx, environment, r)", "read.Extra = maps.Clone(extra)\n\treturn s.write(ctx, environment, read)"}},
		[]string{"TestExtraNeverWritesTheBarrierState"}},
	{"the barrier records an attempt already settled", []edit{{"record.go", "\t\tif _, ok := r.Settled[a.ID]; ok {\n\t\t\treturn false, fmt.Errorf(\"%w: attempt %s\", ErrSettled, a.ID)\n\t\t}\n\t\tif prev, ok := r.Pending[a.ID]; ok {\n\t\t\tif prev.same(a) {\n\t\t\t\treturn false, nil\n\t\t\t}\n\t\t\treturn false, fmt.Errorf(\"barrier: attempt %s is already on record for another request\", a.ID)\n\t\t}\n\t\tr.Pending[a.ID] = a\n\t\tres :=", "\t\tif prev, ok := r.Pending[a.ID]; ok {\n\t\t\tif prev.same(a) {\n\t\t\t\treturn false, nil\n\t\t\t}\n\t\t\treturn false, fmt.Errorf(\"barrier: attempt %s is already on record for another request\", a.ID)\n\t\t}\n\t\tr.Pending[a.ID] = a\n\t\tres :="}},
		[]string{"TestTheBarriersLateRecordOfAnAnswerAlreadySettledIsRefused"}},
	{"an admission refusal of an attempt not on record leaves nothing", []edit{{"record.go", "\t\t\tr.Settled[ev.Attempt] = r.Generation\n\t\t\treturn true, nil\n", "\t\t\treturn false, nil\n"}},
		[]string{"TestTheBarriersLateRecordOfAnAnswerAlreadySettledIsRefused", "TestANewGenerationDropsWhatWasSettled"}},
	{"a new generation keeps what was settled", []edit{{"record.go", "\t\tif r.Phase == PhaseOpen {\n\t\t\tclear(r.Settled)\n\t\t}\n", ""}},
		[]string{"TestANewGenerationDropsWhatWasSettled"}},
	{"the cleanup admission records an attempt already settled", []edit{{"record.go", "\treturn s.change(ctx, environment, func(r *Record) (bool, error) {\n\t\tif _, ok := r.Settled[a.ID]; ok {\n\t\t\treturn false, fmt.Errorf(\"%w: attempt %s\", ErrSettled, a.ID)\n\t\t}\n", "\treturn s.change(ctx, environment, func(r *Record) (bool, error) {\n"}},
		[]string{"TestAClosingRecordKeepsWhatWasSettledForTheCleanup"}},
	{"a new generation drops the settlements of a closing record", []edit{{"record.go", "\t\tif r.Phase == PhaseOpen {\n\t\t\tclear(r.Settled)\n\t\t}\n", "\t\tclear(r.Settled)\n"}},
		[]string{"TestAClosingRecordKeepsWhatWasSettledForTheCleanup"}},
	{"a refusal that is no admission refusal is settled", []edit{{"record.go", "if ev.Kind != EvidenceAnswer || !ev.Admission {", "if ev.Kind != EvidenceAnswer {"}},
		[]string{"TestOnlyTheAdmissionChainsAnswerIsSettled"}},
	{"the audit log's refusal is settled", []edit{{"record.go", "if ev.Kind != EvidenceAnswer || !ev.Admission {", "if !ev.Admission {"}},
		[]string{"TestOnlyTheAdmissionChainsAnswerIsSettled"}},
	{"the settled attempts of a record have no bound", []edit{{"record.go", "if len(r.Settled) >= s.settledLimit() {", "if false && len(r.Settled) >= s.settledLimit() {"}},
		[]string{"TestTheSettledAttemptsOfARecordAreBounded"}},
	{"the close keeps what was settled", []edit{{"record.go", "\t\t\tclear(r.Settled)\n\t\t\treturn true, nil\n\t\tcase PhaseClosing:", "\t\t\treturn true, nil\n\t\tcase PhaseClosing:"}},
		[]string{"TestTheCloseDropsWhatWasSettled"}},
	{"the admission chain's refusal is not an answer", []edit{{"evidence.go", "\tif !definite(code) && !admission {\n\t\treturn Evidence{}, false\n\t}\n\treturn Evidence{Attempt: attempt, Kind: EvidenceAnswer", "\tif !definite(code) {\n\t\treturn Evidence{}, false\n\t}\n\treturn Evidence{Attempt: attempt, Kind: EvidenceAnswer"}},
		[]string{"TestAnAdmissionRefusalIsAnAnswer", "TestAnAdmissionRefusalAfterTheBarrierEndsTheAttempt"}},
	{"a 500 is an admission refusal by its code alone", []edit{{"evidence.go", "return code == http.StatusInternalServerError && reason == metav1.StatusReasonInternalError &&\n\t\tlen(causes) == 1 && causes[0].Type == \"\" && strings.HasPrefix(causes[0].Message, webhookCallFailed) &&\n\t\tmessage == internalErrorPrefix+causes[0].Message", "_, _, _ = reason, message, causes\n\treturn code == http.StatusInternalServerError || strings.HasPrefix(internalErrorPrefix, webhookCallFailed)"}},
		[]string{"TestNoOther5xxIsAnAnswer"}},
	{"any 5xx with the dispatcher's cause is an admission refusal", []edit{{"evidence.go", "return code == http.StatusInternalServerError && reason", "return code >= 500 && reason"}},
		[]string{"TestNoOther5xxIsAnAnswer"}},
	{"the reason of the status is not checked", []edit{{"evidence.go", "reason == metav1.StatusReasonInternalError &&\n", "true &&\n"}},
		[]string{"TestNoOther5xxIsAnAnswer"}},
	{"a refusal with more causes than the dispatcher's is taken", []edit{{"evidence.go", "len(causes) == 1 && causes[0].Type", "len(causes) >= 1 && causes[0].Type"}},
		[]string{"TestNoOther5xxIsAnAnswer"}},
	{"a typed cause is the dispatcher's", []edit{{"evidence.go", "causes[0].Type == \"\" && ", ""}},
		[]string{"TestNoOther5xxIsAnAnswer"}},
	{"the message of the status is not checked", []edit{{"evidence.go", " &&\n\t\tmessage == internalErrorPrefix+causes[0].Message", " && message != \"\""}},
		[]string{"TestNoOther5xxIsAnAnswer"}},
	{"the audit log's admission refusal ends nothing", []edit{{"evidence.go", "\tadmission := end != nil && admissionRefusal(end.Code, end.Reason, end.Message, end.Causes)\n", "\tadmission := false\n"}},
		[]string{"TestAnAdmissionRefusalInTheAuditLogEndsTheAttempt"}},
	{"the record refuses the admission refusal's evidence", []edit{{"evidence.go", "if !definite(e.Code) && !(e.Admission && e.Code == http.StatusInternalServerError) {", "if !definite(e.Code) {"}},
		[]string{"TestAnAdmissionRefusalIsAnAnswer", "TestAnAdmissionRefusalAfterTheBarrierEndsTheAttempt"}},
	{"the operator deletes an environment's namespace on an open record", []edit{{"cleanup.go", "\tif !r.Drained() {\n\t\treturn deny(req, fmt.Sprintf(\"the record of %s is %s with %d pending", "\tif r.Phase != PhaseOpen && !r.Drained() {\n\t\treturn deny(req, fmt.Sprintf(\"the record of %s is %s with %d pending"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"the operator deletes an environment's namespace with a write pending", []edit{{"cleanup.go", "\tif !r.Drained() {\n\t\treturn deny(req, fmt.Sprintf(\"the record of %s is %s with %d pending", "\tif r.Phase != PhaseClosing && !r.Drained() {\n\t\treturn deny(req, fmt.Sprintf(\"the record of %s is %s with %d pending"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"the operator deletes an environment's namespace on a Deleted record", []edit{{"cleanup.go", "\tif !r.Drained() {\n\t\treturn deny(req, fmt.Sprintf(\"the record of %s is %s with %d pending", "\tif !r.Drained() && r.Phase != PhaseDeleted {\n\t\treturn deny(req, fmt.Sprintf(\"the record of %s is %s with %d pending"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"the operator deletes a namespace its environment's record does not name", []edit{{"cleanup.go", "\tif !slices.Contains(r.Namespaces, req.Name) {\n\t\treturn deny(req, fmt.Sprintf(\"namespace %s is not on the record", "\tif false {\n\t\treturn deny(req, fmt.Sprintf(\"namespace %s is not on the record"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"the operator deletes a namespace created again under a name on record", []edit{{"cleanup.go", "if marked, ok := r.DeletingUID(req.Name); !ok || marked != uid {", "if marked, ok := r.DeletingUID(req.Name); !ok || marked == \"\" {"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"the operator deletes a namespace whose deletion is not on record", []edit{{"cleanup.go", "if marked, ok := r.DeletingUID(req.Name); !ok || marked != uid {", "if marked, ok := r.DeletingUID(req.Name); ok && marked != uid {"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"the operator never deletes an environment's namespace", []edit{{"cleanup.go", "\t\t\treturn a.retiring(ctx, req, env, ns.Metadata.UID)\n", "\t\t\treturn deny(req, env)\n"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"a deletion goes on a record that is not drained", []edit{{"record.go", "\t\tif !r.Drained() {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s with %d pending\", ErrNotDrained, environment, r.Phase, len(r.Pending))\n\t\t}\n\t\tif !slices.Contains(r.Namespaces, namespace) {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is not a namespace of %s\", ErrOutsideEnvironment, namespace, environment)\n\t\t}\n\t\tif marked, ok", "\t\tif false {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s with %d pending\", ErrNotDrained, environment, r.Phase, len(r.Pending))\n\t\t}\n\t\tif !slices.Contains(r.Namespaces, namespace) {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is not a namespace of %s\", ErrOutsideEnvironment, namespace, environment)\n\t\t}\n\t\tif marked, ok"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"a deletion of another UID under the name goes on record", []edit{{"record.go", "\t\t\tif marked == uid {\n\t\t\t\treturn false, nil\n\t\t\t}\n\t\t\treturn false, fmt.Errorf(\"%w: the deletion of", "\t\t\tif true {\n\t\t\t\treturn false, nil\n\t\t\t}\n\t\t\treturn false, fmt.Errorf(\"%w: the deletion of"}},
		[]string{"TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained"}},
	{"the move to Deleted does not keep the listing that proved it", []edit{{"record.go", "\tr.AbsenceListing = &listing\n", "\t_ = listing\n"}},
		[]string{"TestAnEnvironmentWithNoNamespaceIsProvedAbsentOnALiveList"}},
	{"the proof of a record with no namespace reads the client's list", []edit{{"absence.go",
		"\tlabeled, err := v.Dynamic.Resource(corev1.SchemeGroupVersion.WithResource(\"namespaces\")).List(ctx,\n\t\tmetav1.ListOptions{LabelSelector: EnvironmentLabel + \"=\" + environment})\n\tif err != nil {\n\t\treturn Absence{}, fmt.Errorf(\"list the namespaces of %s: %w\", environment, err)\n\t}\n\tif labeled.GetContinue() != \"\" {\n\t\treturn Absence{}, fmt.Errorf(\"%w: the listing of the namespaces of %s came in pages\", ErrIncompleteListing, environment)\n\t}\n\tfor _, ns := range labeled.Items {\n\t\tif !slices.Contains(r.Namespaces, ns.GetName()) {\n\t\t\treturn Absence{}, fmt.Errorf(\"%w: namespace %s is labeled for %s but not on its record\", ErrNotAbsent, ns.GetName(), environment)",
		"\tlabeled := &corev1.NamespaceList{}\n\tif err := v.Client.List(ctx, labeled, client.MatchingLabels{EnvironmentLabel: environment}); err != nil {\n\t\treturn Absence{}, fmt.Errorf(\"list the namespaces of %s: %w\", environment, err)\n\t}\n\tfor _, ns := range labeled.Items {\n\t\tif !slices.Contains(r.Namespaces, ns.GetName()) {\n\t\t\treturn Absence{}, fmt.Errorf(\"%w: namespace %s is labeled for %s but not on its record\", ErrNotAbsent, ns.GetName(), environment)"}},
		[]string{"TestAnEnvironmentWithNoNamespaceIsProvedAbsentOnALiveList"}},
	{"the proof of a record with no namespace ignores a labelled namespace", []edit{{"absence.go", "\t\tif !slices.Contains(r.Namespaces, ns.GetName()) {\n\t\t\treturn Absence{}, fmt.Errorf(\"%w: namespace %s is labeled for %s but not on its record\"", "\t\tif false {\n\t\t\treturn Absence{}, fmt.Errorf(\"%w: namespace %s is labeled for %s but not on its record\""}},
		[]string{"TestAnEnvironmentWithNoNamespaceIsProvedAbsentOnALiveList"}},
	{"a condemnation of an older generation goes on record", []edit{{"condemn.go", "\t\tif generation != r.Generation {", "\t\tif false {"}},
		[]string{"TestDeleteOfAnOlderGenerationSendsNothing"}},
	{"an apply keeps a condemned object", []edit{{"apply.go", "if _, condemned := r.Condemned[live.GetUID()]; condemned {", "if _, condemned := r.Condemned[live.GetUID()]; condemned && false {"}},
		[]string{"TestApplyKeepsNoCondemnedObject", "TestANewLeaderFinishesTheDeletionAnOldOneCondemned"}},
	{"a DELETE is not conditional on the read's resourceVersion", []edit{{"condemn.go", "opts := []client.DeleteOption{client.Preconditions{UID: &uid, ResourceVersion: &rv}}", "opts := []client.DeleteOption{client.Preconditions{UID: &uid}}\n\t_ = rv"}},
		[]string{"TestDeleteIsConditionalOnTheReadItChecked"}},
	{"another owner's object is condemned", []edit{{"condemn.go", "\tif !controlledBy(live, owner) {\n\t\treturn false, fmt.Errorf(\"%w: %s %s/%s does not name", "\tif false {\n\t\treturn false, fmt.Errorf(\"%w: %s %s/%s does not name"}},
		[]string{"TestDeleteRefusesAnObjectAnotherOwnerControls"}},
	{"a condemned UID leaves the record on no proof it is gone", []edit{{"condemn.go", "\tif obs.live == nil || obs.live.GetUID() != c.UID {\n\t\treturn nil, nil", "\tif true {\n\t\treturn nil, nil"}},
		[]string{"TestACondemnedUIDLeavesTheRecordOnlyOnceGone"}},
	{"the finish never sends the DELETE again", []edit{{"condemn.go", "\t\tif err := w.sendDelete(ctx, c, live); err != nil {", "\t\tif err := error(nil); err != nil {"}},
		[]string{"TestANewLeaderFinishesTheDeletionAnOldOneCondemned"}},
	{"a condemned object another owner took holds the record", []edit{{"condemn.go", "\t\tif !controlledBy(live, c.Owner) {\n\t\t\tif err := w.Record.clear(ctx, w.Environment, c.UID); err != nil {", "\t\tif false {\n\t\t\tif err := w.Record.clear(ctx, w.Environment, c.UID); err != nil {"}},
		[]string{"TestACondemnedObjectAnotherOwnerTookIsReleased"}},
	{"a leader after a rollback finishes the condemnations it cannot trust", []edit{{"record.go", "\t\tif len(r.Condemned) > 0 && r.CondemnedGeneration != r.Generation {", "\t\tif false {"}},
		[]string{"TestALeaderAfterARollbackReleasesTheCondemnationsItCannotTrust"}},
	{"a takeover by a leader that knows condemnations releases them", []edit{{"record.go", "\t\tr.CondemnedGeneration = generation\n\t\t// Admit refuses", "\t\t// Admit refuses"}},
		[]string{"TestALeaderAfterAnotherThatKnowsCondemnationsFinishesThem"}},
	{"a condemnation does not say its leader knows condemnations", []edit{{"condemn.go", "\t\tr.CondemnedGeneration = generation\n", ""}},
		[]string{"TestALeaderAfterAnotherThatKnowsCondemnationsFinishesThem"}},
	{"a stale leader finishes the condemnations", []edit{{"condemn.go", "\tif r.Generation != w.Generation {\n\t\treturn nil, fmt.Errorf(\"%w: generation %d finishes no condemnation", "\tif false {\n\t\treturn nil, fmt.Errorf(\"%w: generation %d finishes no condemnation"}},
		[]string{"TestAStaleLeaderFinishesNoCondemnation"}},
	{"a leader after a rollback drops a deletion under way", []edit{{"record.go", "\t\t\tfor uid, c := range r.Condemned {\n\t\t\t\tc.Untrusted = true\n\t\t\t\tr.Condemned[uid] = c\n\t\t\t}", "\t\t\tclear(r.Condemned)"}},
		[]string{"TestALeaderAfterARollbackWaitsForADeletionUnderWay"}},
	{"an untrusted condemnation takes its DELETE again", []edit{{"condemn.go", "\t\tif c.Untrusted {", "\t\tif false {"}},
		[]string{"TestALeaderAfterARollbackReleasesTheCondemnationsItCannotTrust"}},
	{"a closing record takes a condemnation", []edit{{"condemn.go", "\t\tif r.Phase != PhaseOpen {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s\", ErrClosed, environment, r.Phase)", "\t\tif false {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s\", ErrClosed, environment, r.Phase)"}},
		[]string{"TestACondemnationNeedsAnOpenRecordAndItsNamespace"}},
	{"a condemnation outside the environment goes on record", []edit{{"condemn.go", "\t\tif !slices.Contains(r.Namespaces, c.Namespace) {", "\t\tif !slices.Contains(r.Namespaces, c.Namespace) && false {"}},
		[]string{"TestACondemnationNeedsAnOpenRecordAndItsNamespace"}},
	{"the DELETE goes before the condemnation", []edit{{"condemn.go", "\tif err := w.Record.Condemn(ctx, w.Environment, w.Generation, c); err != nil {\n\t\treturn false, err\n\t}\n\tif err := w.sendDelete(ctx, c, live); err != nil {\n\t\treturn false, err\n\t}", "\tif err := w.sendDelete(ctx, c, live); err != nil {\n\t\treturn false, err\n\t}\n\tif err := w.Record.Condemn(ctx, w.Environment, w.Generation, c); err != nil {\n\t\treturn false, err\n\t}"}},
		[]string{"TestDeleteOfAnOlderGenerationSendsNothing"}},
}

// causes are the failures that show a mutant caught for its guard, not for a problem of the
// run: the message of the assertion that guards it.
var causes = map[string]string{
	"a hand back of one attempt takes every resolved entry":           "the other attempt's entry left",
	"the audit takes a status event for an attempt of the object":     "a status event for an attempt of the object:",
	"a write of another subresource is admitted":                      "an update of the scale: attempt",
	"a status write that is not an update is admitted":                "a create of the status: attempt",
	"a status attempt is recorded as one of the object":               "want an update of the status of u1",
	"the audit of the object ends a status attempt":                   "the status request's end:",
	"a hold kept by another finalizer is taken for gone":              "the environment ended with its hold stored under",
	"a hold with another finalizer is the operator's":                 "the environment ended on a hold with the finalizer",
	"the operator's events are fenced":                                "event without an attempt",
	"the apply does not hand its attempt's entry back":                "of a barrier attempt is left on cm",
	"the rename leaves the stable entry where it is":                  "want a kept and b released",
	"the apply is not conditional on the rename":                      "apply after a write between the rename and the apply",
	"a conflict of the rename is retried without a read":              "apply after the object moved",
	"recovery leaves the entries of resolved attempts":                "of a barrier attempt is left on cm",
	"an apply goes ahead while an open attempt holds fields":          "want ErrAttemptPending",
	"the rename drops the stable manager's own entry":                 "want a released by the apply that omits it",
	"an apply renames when the stable manager holds nothing":          "want the apply's update alone",
	"an apply that stores nothing is sent":                            "want none",
	"a hand back that moved every time is a conflict of the apply":    "want no ErrApplyConflict",
	"a hand back that stored goes on reading":                         "want ErrHandBackIncomplete false",
	"a removal of finalizers by an attempt skips the record":          "the apply that drops a finalizer on the record's generation",
	"a hand back goes on over an attempt its conflict left open":      "want the record's failure",
	"an unresolved answer is dropped":                                 "want the CREATE's and the hand back's answers",
	"another request's status is taken for the write's answer":        "want no evidence",
	"a hand back writes over an object its check refuses":             "want the check's error",
	"a field another manager owns is not told apart":                  "want ErrApplyConflict and ErrFieldOwned",
	"a moved object is a field another manager owns":                  "between the rename and the apply",
	"an apply writes over an object its check refuses":                "want no attempt and the check's error",
	"a lost create race drops its answer":                             "want ErrApplyConflict with the 409 and the record's failure",
	"the barrier records an attempt already settled":                  "holds attempt",
	"an admission refusal of an attempt not on record leaves nothing": "holds attempt",
	"a new generation keeps what was settled":                         "the new generation kept what was settled",
	"the cleanup admission records an attempt already settled":        "the barrier's late record of the settled cleanup CREATE holds it pending",
	"a new generation drops the settlements of a closing record":      "the barrier's late record of the settled cleanup CREATE holds it pending",
	"a refusal that is no admission refusal is settled":               "only the operator's answer of the admission chain is",
	"the audit log's refusal is settled":                              "only the operator's answer of the admission chain is",
	"the settled attempts of a record have no bound":                  "want ErrSettledFull",
	"the close keeps what was settled":                                "the closing record kept what was settled while open",
	"the admission chain's refusal is not an answer":                  "the admission chain's refusal is not evidence",
	"a 500 is an admission refusal by its code alone":                 "taken as evidence",
	"any 5xx with the dispatcher's cause is an admission refusal":     "taken as evidence",
	"the reason of the status is not checked":                         "another reason: taken as evidence",
	"a refusal with more causes than the dispatcher's is taken":       "two causes: taken as evidence",
	"a typed cause is the dispatcher's":                               "a typed cause: taken as evidence",
	"the message of the status is not checked":                        "another message: taken as evidence",
	"the audit log's admission refusal ends nothing":                  "the audit log's admission refusal ends nothing",
	"the record refuses the admission refusal's evidence":             "the evidence does not end the attempt",
}

// mutantRound numbers the runs of TestMutationsAreCaught in one process (-count): each run's
// mutants take fixture IDs of their own.
var mutantRound atomic.Int64

// The mutants share this process's API server: each runs its own, mutated, webhooks, narrowed
// to its own fixtures (fixtureID), which saves an API server and an etcd per mutant (#1311).
// Once they are done, the audit log must show that no two processes wrote in the same
// namespace or the same object, and a write of every mutant that ran.
func TestMutationsAreCaught(t *testing.T) {
	for name := range causes {
		if !slices.ContainsFunc(mutants, func(m mutant) bool { return m.name == name }) {
			t.Fatalf("cause for %q, which no mutant is", name)
		}
	}
	ms := make([]mutationtest.Mutant, 0, len(mutants))
	for _, m := range mutants {
		edits := make([]mutationtest.Edit, 0, len(m.edits))
		for _, e := range m.edits {
			edits = append(edits, mutationtest.Edit{File: e.file, From: e.from, To: e.to})
		}
		ms = append(ms, mutationtest.Mutant{Name: m.name, Edits: edits, CaughtBy: m.caughtBy, Cause: causes[m.name]})
	}
	if shared.Admin == "" {
		t.Fatal("the mutants run on the control plane this process started, and it started none")
	}
	round := mutantRound.Add(1)
	id := func(i int) string {
		if round == 1 {
			return fmt.Sprintf("m%d", i)
		}
		return fmt.Sprintf("m%dr%d", i, round)
	}
	var ranMu sync.Mutex
	var ran []string
	cfg := mutationtest.Config{Quiet: []string{"pending as expected"}, Env: func(i int) []string {
		spec := shared
		spec.FixtureID = id(i)
		b, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		return []string{sharedEnv + "=" + string(b)}
	}, After: func(i int) error {
		ranMu.Lock()
		ran = append(ran, id(i))
		ranMu.Unlock()
		return removeFixture(context.Background(), id(i))
	}}
	t.Run("mutants", func(t *testing.T) { mutationtest.RunWith(t, cfg, ms) })
	f, err := os.Open(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	found, writers, err := fixtureCollisions(f)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range found {
		t.Errorf("two processes on the shared API server wrote the same object: %s", c)
	}
	// The check reads the fixtures by their User-Agent: a mutant whose writes it does not see
	// would pass it with nothing checked.
	for _, m := range append([]string{"t0"}, ran...) {
		if !slices.Contains(writers, m) {
			t.Errorf("the audit log holds no write of fixture %s", m)
		}
	}
}

// fixtureCollisions reads an audit log and returns what requests of more than one fixture (by
// their User-Agent, fixtureAgent) wrote with success, with the fixtures, and every fixture that
// wrote. A namespace is one fixture's, so two fixtures that write in one namespace collide
// whatever the objects, a collection deleted at once included; in the platform namespace,
// where every fixture keeps its records, and for cluster-scoped objects, the objects are
// compared, and a collection deleted there collides by itself. Requests of no fixture, reads
// and refused writes are left out. The API server keeps the whole run in one file
// (startControlPlane).
func fixtureCollisions(log io.Reader) (collisions, fixtures []string, err error) {
	writers := map[string]map[string]bool{}
	seen := map[string]bool{}
	var bulk []string
	sc := bufio.NewScanner(log)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		var ev struct {
			Stage, Verb, UserAgent string
			ObjectRef              *struct{ APIGroup, Resource, Subresource, Namespace, Name string }
			ResponseStatus         *struct{ Code int }
		}
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return nil, nil, fmt.Errorf("audit line: %w", err)
		}
		id, ok := strings.CutPrefix(ev.UserAgent, fixtureAgent(""))
		if !ok || ev.Stage != "ResponseComplete" || ev.ObjectRef == nil ||
			ev.ResponseStatus == nil || ev.ResponseStatus.Code < 200 || ev.ResponseStatus.Code > 299 ||
			!slices.Contains([]string{"create", "update", "patch", "delete", "deletecollection"}, ev.Verb) {
			continue
		}
		seen[id] = true
		r := ev.ObjectRef
		var key string
		switch {
		case r.Namespace != "" && r.Namespace != platformNamespace:
			key = "namespace " + r.Namespace
		case ev.Verb == "deletecollection":
			// Every fixture's objects of the resource there: one fixture is enough.
			bulk = append(bulk, fmt.Sprintf("every %s/%s in %q by [%s]", r.APIGroup, r.Resource, r.Namespace, id))
			continue
		case r.Name == "":
			// A CREATE by generateName: the object takes a new name of its own.
			continue
		default:
			key = fmt.Sprintf("%s/%s %s/%s", r.APIGroup, r.Resource, r.Namespace, r.Name)
		}
		if writers[key] == nil {
			writers[key] = map[string]bool{}
		}
		writers[key][id] = true
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	out := bulk
	for key, ids := range writers {
		if len(ids) > 1 {
			out = append(out, fmt.Sprintf("%s by %v", key, slices.Sorted(maps.Keys(ids))))
		}
	}
	slices.Sort(out)
	return out, slices.Sorted(maps.Keys(seen)), nil
}
