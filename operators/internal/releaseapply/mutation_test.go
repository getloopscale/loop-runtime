// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it, and what they must say (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a candidate's routes are read as leading to its own instance", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\t\t\t\tserved = celldelivery.InstanceName(base, p.Serving[r.Name])", To: "\t\t\t\tserved = celldelivery.InstanceName(base, p.Roots[r.Name])"}},
		CaughtBy: []string{"TestASecondRevisionOfAServerHasARoute"}, Cause: "want a server whose expectation holds the digest of its route"},
	{Name: "the note of a wait grows past what an Event takes", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "+room > eventNoteLimit {", To: "+room > 1<<20 {"}},
		CaughtBy: []string{"TestTheNoteOfAWaitFitsAnEvent"},
		Cause:    "past the 1024 an Event takes"},
	{Name: "a pass that waits for attempts says nothing", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif len(open) > 0 {\n\t\ta.reportPending(ctx, release, env, open)\n\t}\n", To: ""}},
		CaughtBy: []string{"TestAnUnansweredRootCreateIsNotSentAgain"},
		Cause:    "reported nothing on the release"},
	{Name: "a candidate is proven through the routes of the confirmed instance", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\tcandidate := p.Serving[c.Root.Name] != p.Roots[c.Root.Name]\n", To: "\tcandidate := false\n"}},
		CaughtBy: []string{"TestARouteThatLeadsToTheConfirmedInstanceProvesNothingOfTheCandidate"},
		Cause:    "want none, the confirmed instance serving"},
	{Name: "a route the routers do not serve from the instance yet fails the read", Edits: []mutationtest.Edit{
		{File: "route_prover.go", From: "\tcase errors.Is(err, routes.ErrNotConverged):\n", To: "\tcase false && errors.Is(err, routes.ErrNotConverged):\n"}},
		CaughtBy: []string{"TestAServerIsReadyOnceTheRoutersServeItsHostFromItsInstance"},
		Cause:    "want reason RouteNotProven"},
	{Name: "a component no route leads to is asked about", Edits: []mutationtest.Edit{
		{File: "route_prover.go", From: "\tif c.Served == nil {\n", To: "\tif c.Served == nil && false {\n"}},
		CaughtBy: []string{"TestARouteThatLeadsToTheConfirmedInstanceProvesNothingOfTheCandidate"},
		Cause:    "nil pointer"},
	{Name: "a proof is given whatever the routers answer", Edits: []mutationtest.Edit{
		{File: "route_prover.go", From: "\terr := p.Routers.Serves(ctx, *c.Served)\n", To: "\t_ = p.Routers.Serves(ctx, *c.Served)\n\tvar err error\n"}},
		CaughtBy: []string{"TestAServerIsReadyOnceTheRoutersServeItsHostFromItsInstance"},
		Cause:    "want ready false"},
	{Name: "a refusal to ask the routers is waited out", Edits: []mutationtest.Edit{{File: "route_prover.go",
		From: "case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):", To: "case false && (apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err)):"}},
		CaughtBy: []string{"TestAServerIsReadyOnceTheRoutersServeItsHostFromItsInstance"}, Cause: "want reason HealthUnreadable"},
	{Name: "two workloads of one component are applied", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "if other, ok := names[name]; ok {", To: "if other, ok := names[name]; ok && false {"}},
		CaughtBy: []string{"TestARevisionWithTwoWorkloadsOfOneComponentStalls"},
		Cause:    "want True with reason SnapshotInvalid"},
	{Name: "a prover that fails to ask is taken for a route not proven", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\tcase errors.Is(err, ErrRouteNotProven):\n\t\t// Why", To: "\tcase err != nil:\n\t\t// Why"}},
		CaughtBy: []string{"TestAProverThatFailsMakesTheServersHealthUnreadable"},
		Cause:    "want Unknown with HealthUnreadable"},
	{Name: "a component that could not be read repeats the pass every few seconds", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "c.State == loopruntimev1.ComponentUnknown && c.Reason == string(health.ReasonChangedDuringReading):", To: "c.State == loopruntimev1.ComponentUnknown:"}},
		CaughtBy: []string{"TestAComponentThatCannotBeReadIsUnknown"},
		Cause:    "want the next read after 30s"},
	{Name: "an observation that changed while read is made again slowly", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "c.State == loopruntimev1.ComponentUnknown && c.Reason == string(health.ReasonChangedDuringReading):", To: "false:"}},
		CaughtBy: []string{"TestAnObservationThatChangedWhileReadIsMadeAgainSoon"},
		Cause:    "want 2s"},
	{Name: "a server with no prover is read again at once", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "case c.Reason == string(health.ReasonRouteNotProven) && a.Routes == nil:", To: "case false:"}},
		CaughtBy: []string{"TestAServerIsReadyOnlyWithTheProofOfItsRoute"},
		Cause:    "a server with no prover is read again after 2s"},
	{Name: "a revision with more components than the status holds is applied", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "if len(names) > loopruntimev1.MaxReleaseComponents {", To: "if len(names) > 10*loopruntimev1.MaxReleaseComponents {"}},
		CaughtBy: []string{"TestARevisionWithMoreComponentsThanTheStatusHoldsStalls"},
		Cause:    "want True with reason SnapshotInvalid"},
	{Name: "the route is asked about whatever the Deployment says", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "if res.Reason != health.ReasonRouteNotProven || r.applier.Routes == nil {", To: "if r.applier.Routes == nil {"}},
		CaughtBy: []string{"TestAServerIsReadyOnlyWithTheProofOfItsRoute"},
		Cause:    "while no replica runs"},
	{Name: "a component that cannot be read leaves the status as it was", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\t\t\t\tr = health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusUnknown,", To: "\t\t\t\treturn reconcile.Result{RequeueAfter: healthRecheck}, nil\n\t\t\t\tr = health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusUnknown,"}},
		CaughtBy: []string{"TestAComponentThatCannotBeReadIsUnknown"},
		Cause:    "after a read that failed, want False"},
	{Name: "a role with no rule is read again at once", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\treturn healthRecheck\n}", To: "\treturn healthRetry\n}"}},
		CaughtBy: []string{"TestARoleWithNoRuleIsReadAgainSlowly"},
		Cause:    "want 30s"},
	{Name: "the effects never certify the components they applied", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcertified, err := a.certify(ctx, release, long, len(snap.Roots) == 0)", To: "\t_ = long\n\tcertified, err := reconcile.Result{}, error(nil)"}},
		CaughtBy: []string{"TestAWorkerIsReadyOnlyOnceItsReplicasAre"},
		Cause:    "no pass recorded the health of the components"},
	{Name: "a Deployment another root controls is taken for the component's", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "if obs.Deployment != nil && controlledBy(obs.Deployment.OwnerReferences, c.Owner.UID) {", To: "if obs.Deployment != nil {"}},
		CaughtBy: []string{"TestObjectsItsRootDoesNotControlAreNotTheComponent"},
		Cause:    "a Deployment another root controls"},
	{Name: "a Service another owner controls is taken for the component's", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "if obs.Service != nil && controlledBy(obs.Service.OwnerReferences, c.Owner.UID) {", To: "if obs.Service != nil {"}},
		CaughtBy: []string{"TestObjectsItsRootDoesNotControlAreNotTheComponent"},
		Cause:    "a Service another owner controls"},
	{Name: "a result of another release or component is recorded as the component's", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "if res.Component != c.Name || res.Release != c.Health || c.Health.Epoch != intent.Epoch || c.Health.Revision != intent.Revision {", To: "if false {"}},
		CaughtBy: []string{"TestARuleCertifiesOnlyTheComponentItWasAskedAbout"},
		Cause:    "want ready false"},
	{Name: "a role with no rule is certified by the replica rule", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\tif r, ok := a.Rules[role]; ok {\n\t\treturn r\n\t}", To: "\tif r, ok := a.Rules[role]; ok && r != nil {\n\t\treturn r\n\t}\n\treturn a.ReplicaRule()"}},
		CaughtBy: []string{"TestARuleCertifiesOnlyTheComponentItWasAskedAbout"},
		Cause:    "UnsupportedRole"},
	{Name: "the operator acts on a revision above its level", Edits: []mutationtest.Edit{{File: "effects.go",
		From: "if required > celldelivery.OperatorLevel {", To: "if required > celldelivery.OperatorLevel && false {"}},
		CaughtBy: []string{"TestARevisionAboveTheOperatorLevelStallsBeforeAnyEffect"}, Cause: "want True with reason AboveOperatorLevel"},
	{Name: "a release that is not Ready is not read again", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\t\t\treturn healthRetry\n", To: "\t\t\treturn healthRecheck\n"}},
		CaughtBy: []string{"TestAWorkerIsReadyOnlyOnceItsReplicasAre"},
		Cause:    "a component on its way is read again after 30s"},
	{Name: "every object of the routes is taken for a route to the component", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: `if o.GetKind() == "IngressRoute" && routesTo(o, served) {`, To: `if o != nil && served != "" {`}},
		CaughtBy: []string{"TestTheProverIsAskedAboutTheServersOwnObjects"},
		Cause:    "want Deployment"},
	{Name: "a route of more than hosts is asked by its hosts", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "if !hostRule.MatchString(match) {", To: "if !hostRule.MatchString(match) && false {"}},
		CaughtBy: []string{"TestARouteTheProbeCannotTellAboutIsNotProvable"},
		Cause:    "not hosts alone"},
	{Name: "a route to two services is asked", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "if len(services) != 1 {", To: "if len(services) > 2 {"}},
		CaughtBy: []string{"TestARouteTheProbeCannotTellAboutIsNotProvable"},
		Cause:    "leads to 2 services"},
	{Name: "a route to something other than an instance is asked", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "if !ok || (kind != \"\" && kind != \"Service\") {", To: "if !ok {"}},
		CaughtBy: []string{"TestARouteTheProbeCannotTellAboutIsNotProvable"},
		Cause:    "not a workload instance"},
	{Name: "a route without the revision Middleware last is asked", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "if !revisionOf[workload][last] {", To: "if !revisionOf[workload][last] && false {"}},
		CaughtBy: []string{"TestARouteTheProbeCannotTellAboutIsNotProvable"},
		Cause:    "does not end with the revision Middleware"},
	{Name: "a serving root without a revision is asked for revision 0", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "if revision <= 0 {", To: "if revision < 0 {"}},
		CaughtBy: []string{"TestServedRoutesNeedTheServingRevisionOnRecord"},
		Cause:    "want the serving root's revision missing from the record"},
	{Name: "a domain's routes are left out", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "!preview && units[o.Root] != loopruntimev1.OwnershipUnitRoutes && units[o.Root] != loopruntimev1.OwnershipUnitDomain {", To: "!preview && units[o.Root] != loopruntimev1.OwnershipUnitRoutes {"}},
		CaughtBy: []string{"TestServedRoutesAreTheStableRoutesWithTheServingRevision"},
		Cause:    "want [{Namespace:app"},
	{Name: "the routes are written before the revision Middleware they name", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "a.applyObjects(ctx, w, release, scaled, workloadsFirst(snap, objects), owners)", To: "a.applyObjects(ctx, w, release, scaled, objects, owners)"}},
		CaughtBy: []string{"TestNoRouteNamesARevisionMiddlewareTheNamespaceDoesNotHold"},
		Cause:    "which the namespace did not hold"},
	{Name: "a route names the revision Middleware of a serving instance that has none", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\t\tp.Unrevisioned[p.Serving[r.Name]] = true", To: "\t\t\tp.Unrevisioned[p.Serving[r.Name]] = false"}},
		CaughtBy: []string{"TestNoRouteNamesARevisionMiddlewareTheNamespaceDoesNotHold"},
		Cause:    "which the namespace did not hold"},
	{Name: "a Middleware carries no revision", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\t\tp.Revisions[root] = rec.Roots[root].Revision\n", To: "\t\t\t_ = root\n"}},
		CaughtBy: []string{"TestNoRouteNamesARevisionMiddlewareTheNamespaceDoesNotHold"},
		Cause:    "revision is not known"},
	{Name: "the intent hashes the snapshot as it travels", Edits: []mutationtest.Edit{
		{File: "state.go", From: "digest, err := cellapi.StoredSnapshotDigest(r.Spec.Snapshot)", To: "digest, err := cellapi.SnapshotDigest(cellapi.SnapshotEncodingIdentity, r.Spec.Snapshot)"}},
		CaughtBy: []string{"TestTheIntentHoldsTheCanonicalDigestInEitherEncoding"}, Cause: "want {Epoch:1 Revision:3"},
	{Name: "a snapshot that does not decode is admitted", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tif err != nil {\n\t\treturn refuse(r, st, ReasonSnapshotInvalid", To: "\tif err != nil && false {\n\t\treturn refuse(r, st, ReasonSnapshotInvalid"}},
		CaughtBy: []string{"TestAReleaseWhoseSnapshotDoesNotDecodeIsRefused"}, Cause: "want neither"},
	{Name: "the decoder takes any size as it travels", Edits: []mutationtest.Edit{
		{File: "../../../pkg/cellapi/snapshot_encoding.go", From: "if len(raw) > MaxSnapshotBytes {", To: "if len(raw) > MaxSnapshotBytes && false {"}},
		CaughtBy: []string{"TestAReleaseWhoseSnapshotDoesNotDecodeIsRefused"}, Cause: "identity bytes past what travels"},
	{Name: "the decoder inflates past the bound", Edits: []mutationtest.Edit{
		{File: "../../../pkg/cellapi/snapshot_encoding.go", From: "io.LimitReader(r, MaxDecodedSnapshotBytes+1)", To: "r"}, {File: "../../../pkg/cellapi/snapshot_encoding.go", From: "case n > MaxDecodedSnapshotBytes:", To: "case n < 0:"}},
		CaughtBy: []string{"TestAReleaseWhoseSnapshotDoesNotDecodeIsRefused"}, Cause: "a gzip that inflates past the bound"},
	{Name: "the decoder reads a second gzip member", Edits: []mutationtest.Edit{
		{File: "../../../pkg/cellapi/snapshot_encoding.go", From: "\tr.Multistream(false)\n", To: "\n"}},
		CaughtBy: []string{"TestAReleaseWhoseSnapshotDoesNotDecodeIsRefused"}, Cause: "a gzip of two members"},
	{Name: "the decoder takes bytes after the gzip stream", Edits: []mutationtest.Edit{
		{File: "../../../pkg/cellapi/snapshot_encoding.go", From: "if _, err := src.ReadByte(); err != io.EOF {", To: "if _, err := src.ReadByte(); false && err != io.EOF {"}},
		CaughtBy: []string{"TestAReleaseWhoseSnapshotDoesNotDecodeIsRefused"}, Cause: "a gzip with bytes after it"},
	{Name: "the release's bytes are read as the identity", Edits: []mutationtest.Edit{
		{File: "../../../pkg/cellapi/snapshot_encoding.go", From: "if bytes.HasPrefix(raw, gzipMagic) {", To: "if false {"}},
		CaughtBy: []string{"TestTheIntentHoldsTheCanonicalDigestInEitherEncoding"}, Cause: "want {Epoch:1 Revision:3"},
	{Name: "the effects write before the environment's namespaces are held", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif err := w.HoldAll(ctx, namespaces, a.Operator); err != nil {\n\t\treturn reconcile.Result{}, err\n\t}", To: "\tif err := error(nil); err != nil {\n\t\treturn reconcile.Result{}, err\n\t}"}},
		CaughtBy: []string{"TestEveryNamespaceIsHeldBeforeTheFirstWriteInTheEnvironment"},
		Cause:    "a write was sent while namespaces had no hold"},
	{Name: "a status write goes before the environment's namespaces are held", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif err := w.HoldAll(ctx, namespaces, a.Operator); err != nil {\n\t\treturn nil, err\n\t}", To: "\tif err := error(nil); err != nil {\n\t\treturn nil, err\n\t}"}},
		CaughtBy: []string{"TestEveryNamespaceIsHeldBeforeTheFirstWriteInTheEnvironment"},
		Cause:    "a write was sent while namespaces had no hold"},
	{Name: "the record opens with the release's namespace alone", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "if err := a.Writes.Open(ctx, env, a.Generation, namespaces...); err != nil {", To: "if err := a.Writes.Open(ctx, env, a.Generation, namespaces[:1]...); err != nil {"}},
		CaughtBy: []string{"TestEveryNamespaceIsHeldBeforeTheFirstWriteInTheEnvironment"},
		Cause:    "the record of"},
	{Name: "a record of other namespaces is used as it is", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "!slices.Equal(got, namespaces) {", To: "false && !slices.Equal(got, namespaces) {"}},
		CaughtBy: []string{"TestARecordOfOtherNamespacesIsNotWidened"},
		Cause:    "want ErrRecordNamespaces"},
	{Name: "a binding without the hold's finalizer passes for a hold", Edits: []mutationtest.Edit{
		{File: "../barrier/hold.go", From: "\tif err := held(rb); err != nil {\n\t\treturn err\n\t}\n\tif !slices.Equal(rb.Subjects", To: "\tif !slices.Equal(rb.Subjects"}},
		CaughtBy: []string{"TestABindingThatIsNotTheOperatorsHoldStopsTheEnvironment"},
		Cause:    "want ErrNotHeld"},
	{Name: "a hold of another subject passes for the operator's", Edits: []mutationtest.Edit{
		{File: "../barrier/hold.go", From: "if !slices.Equal(rb.Subjects, []rbacv1.Subject{operator}) {", To: "if false && !slices.Equal(rb.Subjects, []rbacv1.Subject{operator}) {"}},
		CaughtBy: []string{"TestABindingThatIsNotTheOperatorsHoldStopsTheEnvironment"},
		Cause:    "want ErrNotHeld"},
	{Name: "a hold being released passes for a hold", Edits: []mutationtest.Edit{
		{File: "../barrier/hold.go", From: "if existing.DeletionTimestamp != nil {", To: "if false && existing.DeletionTimestamp != nil {"}},
		CaughtBy: []string{"TestABindingThatIsNotTheOperatorsHoldStopsTheEnvironment"},
		Cause:    "want ErrNotHeld"},
	{Name: "the candidate is abandoned before the restore", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif rec.Confirmed != 0 {\n\t\tcandidate, _, _, _, err := a.sharedObjects(ctx, release, rec, rec.Candidate)", To: "\tif err := a.Roots.Abandon(ctx, env, a.Generation, revision); err != nil {\n\t\treturn err\n\t}\n\tif rec.Confirmed != 0 {\n\t\tcandidate, _, _, _, err := a.sharedObjects(ctx, release, rec, rec.Candidate)"}},
		CaughtBy: []string{"TestARestoreThatFailsLeavesTheCandidateOnRecord"},
		Cause:    "after a failed restore the record's candidate is 0"},
	{Name: "the abandonment restores nothing", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif rec.Confirmed != 0 {\n\t\tcandidate, _, _, _, err := a.sharedObjects(ctx, release, rec, rec.Candidate)", To: "\tif false {\n\t\tcandidate, _, _, _, err := a.sharedObjects(ctx, release, rec, rec.Candidate)"}},
		CaughtBy: []string{"TestAnAbandonedCandidateLeavesTheConfirmedReplicasOnASharedRoot"},
		Cause:    "want revision 1's 2"},
	{Name: "the copy is taken from the spec at the confirmation", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif _, err := a.snapshotCopy(ctx, release.Namespace, env, revision); err != nil {\n\t\treturn fmt.Errorf(\"confirm revision %d: %w\", revision, err)\n\t}", To: "\tif err := a.keepSnapshot(ctx, a.writer(env), release, roots.Record{}); err != nil {\n\t\treturn fmt.Errorf(\"confirm revision %d: %w\", revision, err)\n\t}"}},
		CaughtBy: []string{"TestARevisionWithoutACopyIsNotConfirmed"},
		Cause:    "want ErrNoSnapshotCopy"},
	{Name: "a slot overwrites the confirmed copy", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\t\tcase s != nil && rec.Confirmed != 0 && s.Spec.Revision == rec.Confirmed:", To: "\t\tcase false:"}},
		CaughtBy: []string{"TestAnAbandonedCandidateLetsTheNextRevisionPrepare"},
		Cause:    "restore revision 1: no slot holds the revision's snapshot"},
	{Name: "the confirmation writes nothing on the shared roots", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif rec.Confirmed != 0 {\n\t\tend, err := a.writeShared(ctx, release, rec, revision, holdRouteObjects)", To: "\tif false {\n\t\tend, err := a.writeShared(ctx, release, rec, revision, holdRouteObjects)"}},
		CaughtBy: []string{"TestAConfirmationWrittenHalfwayIsWrittenWholeByTheNext"},
		Cause:    "want its error"},
	{Name: "the confirmation writes from the confirmed copy", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "end, err := a.writeShared(ctx, release, rec, revision, holdRouteObjects)", To: "end, err := a.writeShared(ctx, release, rec, rec.Confirmed, holdRouteObjects)"}},
		CaughtBy: []string{"TestAConfirmationKeepsTheSharedRootWhenTheSpecMovedOn"},
		Cause:    "confirm revision 2 with revision 3 in the spec"},
	{Name: "the record confirms before the deferred objects are written", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif rec.Confirmed != 0 {\n\t\tend, err := a.writeShared(ctx, release, rec, revision, holdRouteObjects)", To: "\tif err := a.Roots.Confirm(ctx, env, a.Generation, revision); err != nil {\n\t\treturn err\n\t}\n\tif rec.Confirmed != 0 {\n\t\tend, err := a.writeShared(ctx, release, rec, revision, holdRouteObjects)"},
		{File: "restore.go", From: "\tif err := a.Roots.Confirm(ctx, env, a.Generation, revision); err != nil {\n\t\treturn err\n\t}\n\treturn a.endConfirmRefusal(ctx, release)", To: "\treturn a.endConfirmRefusal(ctx, release)"}},
		CaughtBy: []string{"TestAConfirmationWhoseSharedObjectCannotBeWrittenIsRefused"},
		Cause:    "after the refused confirmation the record confirms 2"},
	{Name: "a refused confirmation leaves no stall", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\t\t\tif _, err := a.stall(ctx, release, ReasonConfirmRefused, refused); err != nil {", To: "\t\t\tif err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestAConfirmationWhoseSharedObjectCannotBeWrittenIsRefused"},
		Cause:    "Stalled after the refused confirmation"},
	{Name: "a repeated confirmation is refused once a newer revision is the candidate", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif rec.Confirmed == revision {\n\t\treturn a.endConfirmRefusal(ctx, release)", To: "\tif rec.Confirmed == revision && rec.Candidate == 0 {\n\t\treturn a.endConfirmRefusal(ctx, release)"}},
		CaughtBy: []string{"TestAConfirmationKeepsTheSharedRootWhenTheSpecMovedOn"},
		Cause:    "confirm revision 2 again with revision 3 the candidate"},
	{Name: "the confirmation that goes through keeps the refusal", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\treturn a.endConfirmRefusal(ctx, release)\n}\n\n// endConfirmRefusal", To: "\treturn nil\n}\n\n// endConfirmRefusal"}},
		CaughtBy: []string{"TestAConfirmationWhoseSharedObjectCannotBeWrittenIsRefused"},
		Cause:    "Stalled after the confirmation that went through"},
	{Name: "a refused confirmation stalls the generation's passes", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\t\t\tif _, err := a.stall(ctx, release, ReasonConfirmRefused, refused); err != nil {", To: "\t\t\tif _, err := a.stall(ctx, release, end.stall, refused); err != nil {"}},
		CaughtBy: []string{"TestAConfirmationWhoseSharedObjectCannotBeWrittenIsRefused"},
		Cause:    "Stalled after the refused confirmation"},
	{Name: "a settled success confirms the record alone", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\t\terr = a.Confirm(ctx, release, candidate)", To: "\t\t\terr = a.Roots.Confirm(ctx, env, a.Generation, candidate)"}},
		CaughtBy: []string{"TestARefusedSettlementIsRetriedAndNeverGivesUpTheCandidate"},
		Cause:    "want the step ended with"},
	{Name: "a settled end gives up the record alone", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\t\terr = a.Abandon(ctx, release, candidate)", To: "\t\t\terr = a.Roots.Abandon(ctx, env, a.Generation, candidate)"}},
		CaughtBy: []string{"TestASettledEndLeavesTheConfirmedReplicasOnASharedRoot"},
		Cause:    "want revision 1's 2"},
	{Name: "a refused settlement gives up the candidate", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\t\terr = a.Confirm(ctx, release, candidate)", To: "\t\t\tif err = a.Confirm(ctx, release, candidate); errors.Is(err, ErrConfirmRefused) {\n\t\t\t\terr = a.Abandon(ctx, release, candidate)\n\t\t\t}"}},
		CaughtBy: []string{"TestARefusedSettlementIsRetriedAndNeverGivesUpTheCandidate"},
		Cause:    "want the step ended with"},
	{Name: "certification-ignores-deferred-conflict", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tif deferred != \"\" {", To: "\tif false {"}},
		CaughtBy: []string{"TestARevisionWhoseDeferredObjectsCannotBeWrittenIsNotCertified"},
		Cause:    "want False, DeferredWriteRefused"},
	{Name: "a component not ready hides the deferred refusal", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tif deferred != \"\" {\n\t\treturn metav1.ConditionFalse, ReasonDeferredWriteRefused", To: "\tif deferred != \"\" && len(st.Components) == len(declared) && st.Components[0].State == loopruntimev1.ComponentReady {\n\t\treturn metav1.ConditionFalse, ReasonDeferredWriteRefused"}},
		CaughtBy: []string{"TestADeferredRefusalOutranksAComponentNotReady"},
		Cause:    "Ready with a component progressing and the deferred objects refused"},
	{Name: "the certification's dry run sees no conflict", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tend, err := a.dryRunObjects(ctx, release, scaled, objects, owners)\n\tif err != nil || end.stall == \"\" {", To: "\t_, _, _ = scaled, objects, owners\n\tend, err := passEnd{}, error(nil)\n\tif err != nil || end.stall == \"\" {"}},
		CaughtBy: []string{"TestTheCertificationSeesASharedObjectAnotherOwnerHolds"},
		Cause:    "the refusal over another owner's PodDisruptionBudget"},
	{Name: "the shared roots are written before their dry run", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif end, err := a.dryRunObjects(ctx, release, scaled, written, owners); err != nil || end.stall != \"\" {", To: "\tif end, err := (passEnd{}), error(nil); err != nil || end.stall != \"\" {"}},
		CaughtBy: []string{"TestARestoreWhoseSharedObjectCannotBeWrittenWritesNothing"},
		Cause:    "it wrote before the dry run refused"},
	{Name: "a pass writes while a condemned object is still there", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif left, err := w.FinishCondemned(ctx); err != nil {\n\t\treturn reconcile.Result{}, err\n\t} else if len(left) > 0 {", To: "\tif left, err := w.FinishCondemned(ctx); err != nil {\n\t\treturn reconcile.Result{}, err\n\t} else if len(left) > 0 && false {"}},
		CaughtBy: []string{"TestAPassWaitsForACondemnedObjectItsRevisionDeclares"},
		Cause:    "want a requeue and no error"},
	{Name: "a pass whose prune met a taken object goes on", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif errors.Is(err, barrier.ErrNotDependent) {\n\t\treturn a.stall(ctx, release, ReasonObjectNotOwned, err)", To: "\tif false {\n\t\treturn a.stall(ctx, release, ReasonObjectNotOwned, err)"}},
		CaughtBy: []string{"TestAPruneLeavesAnObjectTakenOverBeforeItsDelete"},
		Cause:    "the pass whose prune meets the takeover"},
	{Name: "a pass prunes nothing", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tn, err := a.pruneRoots(ctx, w, ns, owners, objects, holdRouteObjects, nil)\n", To: "\tn, err := 0, error(nil)\n"}},
		CaughtBy: []string{"TestACandidateDeletesTheScaledObjectItDropsBeforeItCertifies", "TestAConfirmationDeletesWhatTheRevisionDropsOnASharedRoot"},
		AnyCause: []string{"want a requeue", "kept the confirmed revision's PodDisruptionBudget"}},
	{Name: "a pass that pruned goes on to certify", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t} else if n > 0 {\n\t\treturn reconcile.Result{RequeueAfter: pendingRetry}, nil\n\t}\n\t// Every object of the revision is written", To: "\t} else if n < 0 {\n\t\treturn reconcile.Result{RequeueAfter: pendingRetry}, nil\n\t}\n\t// Every object of the revision is written"}},
		CaughtBy: []string{"TestACandidateDeletesTheScaledObjectItDropsBeforeItCertifies"},
		AnyCause: []string{"want a requeue", "goes on to certify"}},
	{Name: "a pass writes before the deletions on record end", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif left, err := w.FinishCondemned(ctx); err != nil {\n\t\treturn reconcile.Result{}, err", To: "\tif left, err := []barrier.Condemned(nil), error(nil); err != nil {\n\t\treturn reconcile.Result{}, err"}},
		CaughtBy: []string{"TestANewLeaderFinishesADeletionAnOlderOneCondemned"},
		Cause:    "the first pass of the new leader"},
	{Name: "a restore writes before the deletions on record end", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif left, err := w.FinishCondemned(ctx); err != nil {", To: "\tif left, err := []barrier.Condemned(nil), error(nil); err != nil {"}},
		CaughtBy: []string{"TestARestoreFinishesADeletionAnOlderLeaderCondemned"},
		Cause:    "want ErrDependentsLeaving or nothing"},
	{Name: "a restore prunes nothing", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tn, err := a.pruneRoots(ctx, w, release.Namespace, owners, written, routeObjs, elsewhere)", To: "\tn, err, _ := 0, error(nil), elsewhere"}},
		CaughtBy: []string{"TestTheRestoreDeletesWhatOnlyTheCandidatePutOnASharedRoot"},
		Cause:    "want ErrDependentsLeaving"},
	{Name: "a component root takes no Certificate from the routes root", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif owned == nil || root.Spec.Unit != loopruntimev1.OwnershipUnitComponent ||", To: "\tif true || root.Spec.Unit != loopruntimev1.OwnershipUnitComponent ||"}},
		CaughtBy: []string{"TestARevisionWithRoutesOfItsOwnKeepsTheCertificateOfItsComponent"},
		Cause:    "is not controlled by root app-r1"},
	{Name: "any root takes a Certificate from the routes root", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif owned == nil || root.Spec.Unit != loopruntimev1.OwnershipUnitComponent ||", To: "\tif owned == nil ||"}},
		CaughtBy: []string{"TestARevisionWithRoutesOfItsOwnKeepsTheCertificateOfItsComponent"},
		Cause:    "want ObjectNotOwned on the Certificate the first revision's routes root controls"},
	{Name: "a restore deletes a Certificate its revision declares on another root", Edits: []mutationtest.Edit{
		{File: "prune.go", From: "if named[owner][key] || keep[key] {", To: "if named[owner][key] {"}},
		CaughtBy: []string{"TestARevisionWithRoutesOfItsOwnKeepsTheCertificateOfItsComponent"},
		Cause:    "abandon revision 2"},
	{Name: "a restore that pruned drops the candidate", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif n > 0 {\n\t\treturn passEnd{}, fmt.Errorf(\"%w: %d dependents of revision %d's shared roots\"", To: "\tif n < 0 {\n\t\treturn passEnd{}, fmt.Errorf(\"%w: %d dependents of revision %d's shared roots\""}},
		CaughtBy: []string{"TestTheRestoreDeletesWhatOnlyTheCandidatePutOnASharedRoot"},
		Cause:    "want ErrDependentsLeaving"},
	{Name: "the prune deletes an InterceptorRoute", Edits: []mutationtest.Edit{
		{File: "prune.go", From: "\t\t\tif obj.GroupVersionKind().GroupKind() == interceptorRoute {", To: "\t\t\tif false {"}},
		CaughtBy: []string{"TestThePruneLeavesAnInterceptorRouteToHTTPAtZero"},
		Cause:    "left to HTTP at zero"},
	{Name: "a pass and the confirmation delete a router object", Edits: []mutationtest.Edit{
		{File: "prune.go", From: "\t\t\tif obj.GroupVersionKind().Group == routerGroup && !routeObjs[objectKey(routerGroup, obj.GetKind(), obj.GetName())] {", To: "\t\t\tif false {"}},
		CaughtBy: []string{"TestACandidateHoldsTheRouterObjectItDropsOnASharedRoot", "TestAConfirmationHoldsTheRouterObjectTheRevisionDrops"},
		AnyCause: []string{"a served route may lead through", "a route the routers serve may lead through it"}},
	{Name: "the restore deletes a router object the candidate did not put there", Edits: []mutationtest.Edit{
		{File: "prune.go", From: "\t\t\tif obj.GroupVersionKind().Group == routerGroup && !routeObjs[objectKey(routerGroup, obj.GetKind(), obj.GetName())] {", To: "\t\t\tif obj.GroupVersionKind().Group == routerGroup && routeObjs == nil {"}},
		CaughtBy: []string{"TestARestoreLeavesTheRouterObjectsOfAnOlderRevision"},
		Cause:    "a route of revision 1 may lead through it"},
	{Name: "the restore holds a router object only the candidate put there", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "end, err := a.writeShared(ctx, release, rec, rec.Confirmed, candidateRouteObjects(candidate))", To: "_ = candidate\n\t\tend, err := a.writeShared(ctx, release, rec, rec.Confirmed, holdRouteObjects)"}},
		CaughtBy: []string{"TestACandidateHoldsTheRouterObjectItDropsOnASharedRoot"},
		Cause:    "want ErrDependentsLeaving"},
	{Name: "a settlement writes under the generation on record", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif err := a.fence(ctx, env); err != nil {\n\t\treturn passEnd{}, err\n\t}", To: ""}},
		CaughtBy: []string{"TestARestoreFinishesADeletionAnOlderLeaderCondemned"},
		Cause:    "want ErrDependentsLeaving or nothing"},
	{Name: "the prune deletes a ScaledObject in the background", Edits: []mutationtest.Edit{
		{File: "prune.go", From: "\t\tif obj.GroupVersionKind().GroupKind() == scaledObject {", To: "\t\tif false {"}},
		CaughtBy: []string{"TestACandidateDeletesTheScaledObjectItDropsBeforeItCertifies"},
		Cause:    "want terminating in the foreground"},
	{Name: "the copy is not kept at preparation", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t} else if rec.Candidate == release.Spec.Revision {\n\t\tif err := a.keepSnapshot(", To: "\t} else if false {\n\t\tif err := a.keepSnapshot("}},
		CaughtBy: []string{"TestAnAbandonedCandidateLeavesTheConfirmedReplicasOnASharedRoot"},
		Cause:    "confirm revision 1"},
	{Name: "the replaced instance is retired before the routers serve the new one", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "if converged, res, err := a.routesConverged(ctx, release, served, servedErr); !converged || err != nil {", To: "if converged, res, err := true, (reconcile.Result{}), error(nil); !converged || err != nil {"}},
		CaughtBy: []string{"TestTheReplacedInstanceIsRetiredOnlyOnceTheRouteServesTheNewOne", "TestNoProbeRetiresNothing"},
		Cause:    "want Retained"},
	{Name: "a route the routers do not serve yet is taken for converged", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "\t\tif err == nil {\n\t\t\tcontinue\n\t\t}", To: "\t\tif err == nil || true {\n\t\t\tcontinue\n\t\t}"}},
		CaughtBy: []string{"TestTheReplacedInstanceIsRetiredOnlyOnceTheRouteServesTheNewOne"},
		Cause:    "while the routers serve it"},
	{Name: "the release never says RouteNotConverged", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "a.now().Sub(c.LastTransitionTime.Time) >= a.routeDeadline() {", To: "a.now().Sub(c.LastTransitionTime.Time) >= a.routeDeadline()+1e18 {"}},
		CaughtBy: []string{"TestARouteThatDoesNotConvergeInTimeKeepsTheReplacedInstance"},
		Cause:    "want False RouteNotConverged"},
	{Name: "the deadline counts from nothing", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "a.now().Sub(c.LastTransitionTime.Time) >= a.routeDeadline() {", To: "a.now().Sub(c.LastTransitionTime.Time) >= 0 {"}},
		CaughtBy: []string{"TestARouteThatDoesNotConvergeInTimeKeepsTheReplacedInstance"},
		Cause:    "want False RouteConverging"},
	{Name: "the deadline of an earlier revision counts", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "c != nil && c.ObservedGeneration != release.Generation {\n\t\tmeta.RemoveStatusCondition", To: "c != nil && false {\n\t\tmeta.RemoveStatusCondition"}},
		CaughtBy: []string{"TestADeadlineOfAnEarlierRevisionDoesNotCount"},
		Cause:    "want False RouteConverging"},
	{Name: "the retirement writes the status on the read the certification wrote over", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "retired, err := a.retire(ctx, current, snap, objects, placement)", To: "retired, err := a.retire(ctx, release, snap, objects, placement)"}},
		CaughtBy: []string{"TestTheRouteConditionFollowsTheCertificationOfTheSamePass"},
		Cause:    "the apply conflicts with the object as it now is"},
	{Name: "the stall of an ended revision asks for no pass that retires its candidate's roots", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\treturn reconcile.Result{RequeueAfter: nextStep}, nil\n\t}\n\t// The hold is what the absence proof stands on", To: "\t\treturn reconcile.Result{}, nil\n\t}\n\t// The hold is what the absence proof stands on"}},
		CaughtBy: []string{"TestTheRootsOfAGivenUpCandidateAreRetiredWhileItsRevisionHasEnded"},
		Cause:    "asks for no next pass"},
	{Name: "a pass of a candidate retires the revision the core still serves", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "if rec.Candidate != 0 || rec.Confirmed != release.Spec.Revision {", To: "if rec.Confirmed == 0 {"}},
		CaughtBy: []string{"TestNothingIsRetiredBeforeTheCoreActivatesTheCandidate"},
		Cause:    "no root is retired while revision 2 is being prepared"},
	{Name: "no probe proves the route", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "\t\tif a.RouteConvergence == nil {\n\t\t\terr = fmt.Errorf(\"%w: the operator has no route probe\", routes.ErrNotConverged)", To: "\t\tif a.RouteConvergence == nil {\n\t\t\terr = nil"}},
		CaughtBy: []string{"TestNoProbeRetiresNothing"},
		Cause:    "RouteConverging"},
	{Name: "a status write goes on over an attempt a lost answer left", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\topen, err := a.openAttempts(ctx, release, env, w)\n\tif err != nil {\n\t\treturn nil, err\n\t}", To: "\topen, err := []barrier.OpenAttempt(nil), error(nil)\n\t_ = a.openAttempts\n\tif err != nil {\n\t\treturn nil, err\n\t}"}},
		CaughtBy: []string{"TestAStatusWriteAfterALostAnswerEndsItFirst"},
		Cause:    "want the lost one ended first"},
	{Name: "the hand back writes to a release that replaced the one read", Edits: []mutationtest.Edit{
		{File: "../barrier/apply.go", From: "if o.follows != nil && live.GetUID() != o.follows.uid {", To: "if false && o.follows != nil && live.GetUID() != o.follows.uid {"}},
		CaughtBy: []string{"TestAHandBackFollowsTheReleaseItRead"},
		Cause:    "under a hand back decided on the release it replaced"},
	{Name: "the recovery does not follow its read", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "err = w.HandBack(ctx, obj, FieldManagerStatus, barrier.Status(), barrier.Follows(release.UID, release.ResourceVersion))", To: "err = w.HandBack(ctx, obj, FieldManagerStatus, barrier.Status())"}},
		CaughtBy: []string{"TestARecoveryFollowsTheReleaseItRead"},
		Cause:    "under a recovery decided on the release it replaced"},
	{Name: "the recovery drops the answer to its hand back", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "if rerr := a.resolve(ctx, Environment(release), err); rerr != nil {", To: "if rerr := error(nil); rerr != nil {"}},
		CaughtBy: []string{"TestARecoveryEndsItsHandBackOnItsAnswer"},
		Cause:    "after the denied hand back, want its answer to end it"},
	{Name: "a stalled release leaves its last status write open", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "if _, err := a.endAttempts(ctx, release); errors.Is(err, barrier.ErrAttemptPending) {", To: "if _, err := (*barrier.Writer)(nil), error(nil); errors.Is(err, barrier.ErrAttemptPending) {"}},
		CaughtBy: []string{"TestAStalledReleaseEndsItsLastStatusWrite"},
		Cause:    "open on a stalled release after its pass"},
	{Name: "the reconciler leaves a status held by an attempt", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "if barrier.HeldByAttempts(release, \"status\") {", To: "if false && barrier.HeldByAttempts(release, \"status\") {"}},
		CaughtBy: []string{"TestTheReconcilerHandsBackAStatusLeftWithAnAttempt"},
		Cause:    "the pass after the cut hand back"},
	{Name: "the reconciler's intent goes around the barrier", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "r.Effects.RecordStatus(ctx, release, d.Status)", To: "RecordStatus(ctx, r.Client, release, d.Status)"}},
		CaughtBy: []string{"TestTheReconcilersStatusWritesGoThroughTheBarrier"},
		Cause:    "must name its attempt in its field manager"},
	{Name: "a stall goes around the barrier", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "return reconcile.Result{}, a.RecordStatus(ctx, release, st)", To: "return reconcile.Result{}, RecordStatus(ctx, a.Client, release, st)"}},
		CaughtBy: []string{"TestAStalledGenerationHasNoFurtherEffect"},
		Cause:    "must name its attempt in its field manager"},
	{Name: "the dry run of a status goes to the object", Edits: []mutationtest.Edit{
		{File: "../barrier/apply.go", From: "err = w.Client.SubResource(subresource).Apply(ctx, client.ApplyConfigurationFromUnstructured(dry), client.FieldOwner(stable), client.DryRunAll)", To: "err = w.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(dry), client.FieldOwner(stable), client.DryRunAll)"}},
		CaughtBy: []string{"TestTheStatusIsWrittenAsAnAttempt"},
		Cause:    "want the Stalled condition the write set"},
	{Name: "the status is not registered with the fence", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: "Resources: []string{\"*\", \"*/\" + statusSubresource}", To: "Resources: []string{\"*\"}"}},
		CaughtBy: []string{"TestTheOperatorsStatusWritesAreFenced"},
		Cause:    "status patch without an attempt: <nil>"},
	{Name: "the status goes around the barrier", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t_, err = w.Apply(ctx, apply, FieldManagerStatus, barrier.Status(), barrier.Follows(release.UID, release.ResourceVersion))", To: "\t_, _, _ = barrier.Status, apply, w\n\terr = RecordStatus(ctx, a.Client, release, status)"}},
		CaughtBy: []string{"TestTheStatusIsWrittenAsAnAttempt"},
		Cause:    "must name its attempt in its field manager"},
	{Name: "the status write does not follow its read", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "w.Apply(ctx, apply, FieldManagerStatus, barrier.Status(), barrier.Follows(release.UID, release.ResourceVersion))", To: "w.Apply(ctx, apply, FieldManagerStatus, barrier.Status())"}},
		CaughtBy: []string{"TestTheStatusIsWrittenAsAnAttempt"},
		Cause:    "RecordStatus on a read the status moved past"},
	{Name: "the status is applied to the object", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "w.Apply(ctx, apply, FieldManagerStatus, barrier.Status(), barrier.Follows(", To: "w.Apply(ctx, apply, FieldManagerStatus, barrier.Follows("}},
		CaughtBy: []string{"TestTheStatusIsWrittenAsAnAttempt"},
		Cause:    "want the Stalled condition the write set"},
	{Name: "the hand back of the status leaves it on the object", Edits: []mutationtest.Edit{
		{File: "../barrier/apply.go", From: "\t\tSubresource: subresource, APIVersion: version,", To: "\t\tAPIVersion: version,"}},
		CaughtBy: []string{"TestTheStatusIsWrittenAsAnAttempt"},
		Cause:    "on the status in"},
	{Name: "a stale leader's attempt is admitted", Edits: []mutationtest.Edit{
		{File: "../barrier/record.go", From: "if !a.Controller && a.Generation != r.Generation {", To: "if false && !a.Controller && a.Generation != r.Generation {"}},
		CaughtBy: []string{"TestALeaderWhoseRecordMovesOnBeforeItsWriteArrivesWritesNoStatus"},
		Cause:    "RecordStatus of a leader the record moved past before its write arrived: <nil>"},
	{Name: "a new intent starts effects before it is recorded", Edits: []mutationtest.Edit{
		{File: "state.go", From: "return Decision{Status: st, Persist: true}", To: "return Decision{Status: st, Persist: true, Effects: true}"}},
		CaughtBy: []string{"TestNoEffectBeforeTheIntentIsRecorded"},
		Cause:    "want the intent recorded and no effect"},
	{Name: "the reconciler starts effects without its finalizer", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "if release.DeletionTimestamp == nil && !slices.Contains(", To: "if false && !slices.Contains("}},
		CaughtBy: []string{"TestEffectsStartOnlyAfterFinalizerAndIntentArePersisted"},
		Cause:    "want the finalizer alone"},
	{Name: "the reconciler starts effects on the read that decided the intent", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\treturn reconcile.Result{RequeueAfter: nextStep}, nil\n\t}\n\tif !d.Effects {", To: "\t\td.Effects = true\n\t}\n\tif !d.Effects {"}},
		CaughtBy: []string{"TestEffectsStartOnlyAfterFinalizerAndIntentArePersisted", "TestNewRevisionIsIntendedBeforeItsEffects"},
		Cause:    "no effect"},
	{Name: "the intent is written without the resourceVersion of the read", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\"uid\": string(release.UID), \"resourceVersion\": release.ResourceVersion,", To: "\"uid\": string(release.UID),"}},
		CaughtBy: []string{"TestIntentOfAStaleReadIsRefused"},
		Cause:    "want a conflict"},
	{Name: "the status is written by a whole-object update", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "if err := c.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(apply), client.FieldOwner(FieldManagerStatus)); err != nil {",
			To: "release.Status = status\n\t_ = apply\n\tif err := c.Status().Update(ctx, release, client.FieldOwner(FieldManagerStatus)); err != nil {"}},
		CaughtBy: []string{"TestStatusWriteKeepsWhatOtherWritersOwn"},
		Cause:    "the operator's status manager wrote by Update, want apply only"},
	{Name: "a lower revision replaces the intent", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case c < 0:", To: "case c < 0 && false:"}},
		CaughtBy: []string{"TestOlderOrChangedSpecIsRefused"},
		Cause:    "want it kept"},
	{Name: "another snapshot under the intent's revision replaces it", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case c == 0 && want.SnapshotDigest != st.Intent.SnapshotDigest:", To: "case c == 0 && want.SnapshotDigest != st.Intent.SnapshotDigest && false:"}},
		CaughtBy: []string{"TestOlderOrChangedSpecIsRefused"},
		Cause:    "the_same_revision_with_another_snapshot"},
	{Name: "the intent is compared by revision alone", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case a.Epoch != b.Epoch:", To: "case false:"}},
		CaughtBy: []string{"TestOlderOrChangedSpecIsRefused", "TestNewRevisionInvalidatesReadiness"},
		Cause:    "epoch"},
	{Name: "a new intent keeps the observations of the previous revision", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tst.Components = nil\n", To: "\n"}},
		CaughtBy: []string{"TestNewRevisionInvalidatesReadiness", "TestNewRevisionIsIntendedBeforeItsEffects"},
		Cause:    "observation"},
	{Name: "a new intent keeps Ready", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tsetCondition(&st, r.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, ReasonRevisionAccepted,", To: "\t_ = fmt.Sprint(r.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, ReasonRevisionAccepted,"}},
		CaughtBy: []string{"TestNoEffectBeforeTheIntentIsRecorded", "TestNewRevisionInvalidatesReadiness", "TestNewRevisionIsIntendedBeforeItsEffects"},
		Cause:    "Ready"},
	{Name: "a deleted release starts effects", Edits: []mutationtest.Edit{
		{File: "state.go", From: "return Decision{Status: st, Persist: changed}\n\t}\n\twant, err := IntentOf(r)", To: "return Decision{Status: st, Persist: changed, Effects: true}\n\t}\n\twant, err := IntentOf(r)"}},
		CaughtBy: []string{"TestDeletionStartsNoEffect"},
		Cause:    "want Deleting recorded and no effect"},
	{Name: "a component of another revision certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "|| obs[0].Revision != st.Intent.Revision ||", To: "||"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "a_component_ready_for_the_previous_revision"},
	{Name: "a status computed from another generation certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "err != nil || st.ObservedGeneration != r.Generation || st.Intent == nil", To: "err != nil || st.Intent == nil"}},
		CaughtBy: []string{"TestReadyNeedsTheObservedGenerationOfTheRelease"},
		Cause:    "a status computed from generation 0"},
	{Name: "a status whose intent is not the spec's certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "|| st.Intent == nil || *st.Intent != want ||", To: "|| st.Intent == nil || false && *st.Intent != want ||"}},
		CaughtBy: []string{"TestReadyNeedsTheIntentOfTheSpec"},
		Cause:    "revision 4 with the intent of revision 3"},
	{Name: "a component that is not Ready certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case obs[0].State != loopruntimev1.ComponentReady:", To: "case obs[0].State == \"\":"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "a_server_ready_and_its_worker_progressing"},
	{Name: "a declared component without an observation certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\t\tobs := byName[name]\n\t\tswitch {\n\t\tcase len(obs) != 1:", To: "\t\tobs := byName[name]\n\t\tif len(obs) == 0 {\n\t\t\tcontinue\n\t\t}\n\t\tswitch {\n\t\tcase len(obs) != 1:"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "a declared component not observed: Ready"},
	{Name: "an observation the revision does not declare is ignored", Edits: []mutationtest.Edit{
		{File: "state.go", From: "if !seen[name] {", To: "if false {"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "an_observed_component_the_revision_does_not_declare"},
	{Name: "a revision without components certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "if len(declared) == 0 {", To: "if false {"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "no_component_declared"},
	{Name: "a message is bound in characters", Edits: []mutationtest.Edit{
		{File: "state.go", From: "if len(s) <= n {", To: "if utf8.RuneCountInString(s) <= n {"}},
		CaughtBy: []string{"TestStatusMessagesStayWithinTheirBound"},
		Cause:    "want at most 1024 bytes"},
	{Name: "the ellipsis is not counted in the bound", Edits: []mutationtest.Edit{
		{File: "state.go", From: "end := n - len(ellipsis)", To: "end := n"}},
		CaughtBy: []string{"TestStatusMessagesStayWithinTheirBound"},
		Cause:    "want at most 1024 bytes"},
	{Name: "a refused spec keeps Ready", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tchanged = setCondition(&st, r.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, reason, message) || changed\n", To: "\n"}},
		CaughtBy: []string{"TestRefusedSpecWithdrawsReadiness"},
		Cause:    "a refused spec kept Ready"},
	{Name: "a refusal is never recorded", Edits: []mutationtest.Edit{
		{File: "state.go", From: "metav1.ConditionFalse, reason, message) || changed\n\treturn Decision{Status: st, Persist: changed}", To: "metav1.ConditionFalse, reason, message) || changed\n\treturn Decision{Status: st, Persist: changed && false}"}},
		CaughtBy: []string{"TestRefusedSpecWithdrawsReadiness"},
		Cause:    "want the refusal recorded"},
	{Name: "an observation of another epoch certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case obs[0].Epoch != st.Intent.Epoch || ", To: "case "}},
		CaughtBy: []string{"TestReadyNeedsObservationsOfTheIntent"},
		Cause:    "an observation of another epoch certified"},
	{Name: "an observation of another generation certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: " || obs[0].Generation != st.Intent.Generation:", To: ":"}},
		CaughtBy: []string{"TestReadyNeedsObservationsOfTheIntent"},
		Cause:    "an observation of another generation certified"},
	{Name: "a status of another observed revision certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: " ||\n\t\tst.ObservedRevision != st.Intent.Revision {", To: " {"}},
		CaughtBy: []string{"TestReadyNeedsTheObservedRevisionOfTheIntent"},
		Cause:    "observed revision 1 certified revision 3"},
	{Name: "a release being deleted certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "if r.DeletionTimestamp != nil || st.Phase == loopruntimev1.ReleaseDeleting {", To: "if false {"}},
		CaughtBy: []string{"TestDeletingReleaseIsNeverReady"},
		Cause:    "certified: Ready"},
	{Name: "a certified release stays Reconciling", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\t\treconciling = metav1.ConditionFalse\n", To: "\n"}},
		CaughtBy: []string{"TestCertifiedReleaseIsNotReconciling"},
		Cause:    "want False"},
	{Name: "the intent is compared with the spec by revision alone", Edits: []mutationtest.Edit{
		{File: "state.go", From: "|| st.Intent == nil || *st.Intent != want ||", To: "|| st.Intent == nil || st.Intent.Revision != want.Revision ||"}},
		CaughtBy: []string{"TestReadyNeedsEveryFieldOfTheSpecsIntent"},
		Cause:    "certified: Ready"},
	{Name: "the status apply sends the conditions of other writers", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\treturn !slices.Contains(OperatorConditions, c.Type)\n", To: "\t\treturn false && !slices.Contains(OperatorConditions, c.Type)\n"}},
		CaughtBy: []string{"TestStatusWriteKeepsWhatOtherWritersOwn"},
		Cause:    "owns the other writer's condition"},
	{Name: "the reconciler acts on a release a newer operator wrote", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "if err := checkStatusSchema(release); err != nil {\n\t\tnewerStatusSchemaRefusals.Inc()", To: "if err := checkStatusSchema(release); false && err != nil {\n\t\tnewerStatusSchemaRefusals.Inc()"}},
		CaughtBy: []string{"TestOlderOperatorRefusesVisiblyAndStartsNoEffect"},
		Cause:    "effects started on a release a newer operator wrote"},
	{Name: "the status is recorded over a newer status schema", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "if err := checkStatusSchema(release); err != nil {\n\t\treturn nil, fmt.Errorf(\"record the status: %w\", err)", To: "if err := checkStatusSchema(release); false && err != nil {\n\t\treturn nil, fmt.Errorf(\"record the status: %w\", err)"}},
		CaughtBy: []string{"TestOlderOperatorKeepsTheStatusANewerOneWrote", "TestRecordStatusRefusesANewerSchemaBeforeAnyRequest"},
		Cause:    "want ErrNewerStatusSchema before any"},
	{Name: "the operator refuses the status of its own schema", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "v > loopruntimev1.EnvironmentReleaseStatusSchemaVersion {", To: "v >= loopruntimev1.EnvironmentReleaseStatusSchemaVersion {"}},
		CaughtBy: []string{"TestOperatorKeepsOperatingOnTheStatusOfItsOwnSchema"},
		Cause:    "RecordStatus on a status of this operator's schema"},
	{Name: "the operator refuses only the schema right above its own", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "v > loopruntimev1.EnvironmentReleaseStatusSchemaVersion {", To: "v == loopruntimev1.EnvironmentReleaseStatusSchemaVersion+1 {"}},
		CaughtBy: []string{"TestRecordStatusRefusesANewerSchemaBeforeAnyRequest"},
		Cause:    "status apply attempted after 1 status writes"},
	{Name: "the status is written without its schema version", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\tst[\"schemaVersion\"] = required\n", To: "\t_ = required\n"}},
		CaughtBy: []string{"TestOlderOperatorKeepsTheStatusANewerOneWrote"},
		Cause:    "want 1, the schema of its fields"},
	{Name: "the status requires the newest schema its writer knows", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "required := int64(1)", To: "required := knownSchema(since)"}},
		CaughtBy: []string{"TestStatusRequiresTheLowestSchemaThatKnowsItsFields"},
		Cause:    "want 1"},
	{Name: "the fields of list elements are not counted", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "\t\tcase []any:\n\t\t\tfor _, child := range v {", To: "\t\tcase []any:\n\t\t\tfor _, child := range v[:0] {"}},
		CaughtBy: []string{"TestStatusRequiresTheLowestSchemaThatKnowsItsFields"},
		Cause:    "a_field_of_schema_2_in_one_list_element"},
	{Name: "a status field the table does not record is written", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "\t\t\tif !ok {\n\t\t\t\treturn fmt.Errorf(\"%s: %w\", path, errUnknownStatusField)", To: "\t\t\tif !ok && false {\n\t\t\t\treturn fmt.Errorf(\"%s: %w\", path, errUnknownStatusField)"}},
		CaughtBy: []string{"TestStatusRequiresTheLowestSchemaThatKnowsItsFields"},
		Cause:    "want ErrUnknownStatusField"},
	{Name: "an object of the status is not checked against the table", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "\t\tif path != \"\" {\n\t\t\ts, ok := since[path]", To: "\t\tif _, object := v.(map[string]any); path != \"\" && !object {\n\t\t\ts, ok := since[path]"}},
		CaughtBy: []string{"TestStatusRequiresTheLowestSchemaThatKnowsItsFields"},
		Cause:    "an_empty_object_of_schema_2"},
	{Name: "a refused release gets no event", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "r.Events.Eventf(release, nil, corev1.EventTypeWarning,", To: "_ = fmt.Sprint(release, nil, corev1.EventTypeWarning,"}},
		CaughtBy: []string{"TestOlderOperatorRefusesVisiblyAndStartsNoEffect"},
		Cause:    "no event on the refused release"},
	{Name: "a refused release is not counted", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\tnewerStatusSchemaRefusals.Inc()\n", To: "\n"}},
		CaughtBy: []string{"TestOlderOperatorRefusesVisiblyAndStartsNoEffect"},
		Cause:    "the refusal counter grew by 0"},
	{Name: "the CRD lets a status write drop the schema version or the status", Edits: []mutationtest.Edit{
		{File: "../../config/crd/bases/runtime.getloopscale.com_environmentreleases.yaml", From: "rule: '!has(oldSelf.status) || !has(oldSelf.status.schemaVersion) ||", To: "rule: 'true ||"}},
		CaughtBy: []string{"TestOperatorWithoutTheSchemaFenceIsRefusedByTheAPIServer"},
		Cause:    "want the CRD to refuse it"},
	{Name: "a status with a field no published release knows is written", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\tif required > writable {\n", To: "\tif required > writable && false {\n"}},
		CaughtBy: []string{"TestRecordStatusRefusesAFieldNoPublishedReleaseKnows"},
		Cause:    "want ErrUnreleasedStatusSchema for components[name=web].diagnosis.pod before any"},
	{Name: "a status of the writable schema is refused", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "if s := since[paths[p]]; s > writable {", To: "if s := since[paths[p]]; s >= writable {"}},
		CaughtBy: []string{"TestRecordStatusRefusesAFieldNoPublishedReleaseKnows"},
		Cause:    "components[name=web].diagnosis, a field of status schema 1"},
	{Name: "a field the status read holds is refused", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "\t\t\tif _, ok := held[p]; !ok {\n", To: "\t\t\tif _, ok := held[p]; !ok || ok {\n"}},
		CaughtBy: []string{"TestRecordStatusRefusesAFieldNoPublishedReleaseKnows"},
		Cause:    "a field of schema 2 the status read holds, with schema 1 writable"},
	{Name: "a list element is not told apart by its key", Edits: []mutationtest.Edit{
		{File: "schema.go", From: "walk(path+\"[\"+elementKey(child, i)+\"]\", schemaPath+\"[]\", child)", To: "walk(path+\"[\"+elementKey(nil, i*0)+\"]\", schemaPath+\"[]\", child)"}},
		CaughtBy: []string{"TestRecordStatusRefusesAFieldNoPublishedReleaseKnows"},
		Cause:    "a field of schema 2 the status read holds on another component"},
	{Name: "a schema version with a leading zero is read", Edits: []mutationtest.Edit{
		{File: "schema.go", From: " || strconv.FormatInt(v, 10) != key {", To: " {"}},
		CaughtBy: []string{"TestParseFieldSinceRefusesANonCanonicalVersion"},
		Cause:    "want a failure"},
	{Name: "the operator writes the newest schema it knows", Edits: []mutationtest.Edit{
		{File: "../../api/v1/delivery_types.go", From: "const EnvironmentReleaseStatusWritableSchemaVersion int64 = 1\n", To: "const EnvironmentReleaseStatusWritableSchemaVersion int64 = EnvironmentReleaseStatusSchemaVersion + 1\n"}},
		CaughtBy: []string{"TestStatusSchemaFollowsThePublishedReleases"},
		Cause:    "EnvironmentReleaseStatusWritableSchemaVersion is 3, outside 1.."},
	{Name: "a patch is no effect", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\tcase http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:", To: "\tcase http.MethodPost, http.MethodPut, http.MethodDelete:"}},
		CaughtBy: []string{"TestEveryWriteOfTheOperatorIsAnEffect"},
		Cause:    "and the effect log does not"},
	{Name: "a dry run is an effect", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\tif dry {\n\t\treturn t.next.RoundTrip(req)", To: "\tif dry && false {\n\t\treturn t.next.RoundTrip(req)"}},
		CaughtBy: []string{"TestEveryWriteOfTheOperatorIsAnEffect"},
		Cause:    "nor a dry run"},
	{Name: "a delete reads its dry run from the query", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\tdry = len(sent.options.DryRun) > 0\n", To: "\n"}},
		CaughtBy: []string{"TestEveryWriteOfTheOperatorIsAnEffect"},
		Cause:    "and the effect log does not"},
	{Name: "an effect does not read the preconditions it sends", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\te.PreconditionUID, e.PreconditionResourceVersion = sent.uid, sent.resourceVersion\n", To: "\t\t_ = sent.uid\n"}},
		CaughtBy: []string{"TestEveryWriteOfTheOperatorIsAnEffect"},
		Cause:    "update a: precondition"},
	{Name: "a protobuf body is not read", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\tcase runtime.ContentTypeProtobuf:\n\t\treturn decodeProtobuf(body)", To: "\tcase runtime.ContentTypeProtobuf:\n\t\treturn s, nil"}},
		CaughtBy: []string{"TestEveryWriteOfTheOperatorIsAnEffect"},
		Cause:    "creates of a"},
	{Name: "an apply is recorded as a patch", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\te.Verb = VerbApply\n", To: "\n"}},
		CaughtBy: []string{"TestEveryWriteOfTheOperatorIsAnEffect"},
		Cause:    "effects apply b"},
	{Name: "an effect does not name its attempt", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\te.Attempt, _ = barrier.AttemptIDOf(req.Context())\n", To: "\t_, _ = barrier.AttemptIDOf(req.Context())\n"}},
		CaughtBy: []string{"TestEveryWriteOfTheOperatorIsAnEffect"},
		Cause:    "create c: attempt"},
	{Name: "an effect does not name its release", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\te.ReleaseUID, e.Revision = r.uid, r.revision\n", To: "\t\t_ = r\n"}},
		CaughtBy: []string{"TestEveryWriteOfTheOperatorIsAnEffect"},
		Cause:    "creates of a"},
	{Name: "an effect takes another controller's reference for its root", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "ref[\"controller\"] == true && ref[\"apiVersion\"] == loopruntimev1.GroupVersion.String() && ref[\"kind\"] == \"OwnershipRoot\"", To: "ref[\"controller\"] == true"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "a_foreign_controller"},
	{Name: "a strategic merge patch that removes the root names it", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\tif _, directive := ref[\"$patch\"]; directive {", To: "\t\tif _, directive := ref[\"$patch\"]; directive && false {"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "removes_the_root_reference"},
	{Name: "a create is conditional on the UID it sends", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\tcase e.Verb != VerbCreate:", To: "\tdefault:"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "copies_the_UID"},
	{Name: "an eviction is not read as a delete", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: " || e.Subresource == \"eviction\"\n", To: "\n"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "an_eviction"},
	{Name: "a namespace is its own namespace", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\te.Namespace = \"\"\n", To: "\n"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "a_delete_of_a_namespace"},
	{Name: "a refused delete of a collection stored nothing", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\tif e.Verb == VerbDeleteCollection && e.Outcome == OutcomeRefused {", To: "\t\tif false {"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "a_delete_of_a_collection"},
	{Name: "a 5xx is a refused effect", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "case code >= 400 && code < 500 && code != http.StatusRequestTimeout:", To: "case code >= 400:"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "a_503"},
	{Name: "a 408 is a refused effect", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "case code >= 400 && code < 500 && code != http.StatusRequestTimeout:", To: "case code >= 400 && code < 500:"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "a_408"},
	{Name: "a write for no resource is sent unrecorded", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\tif !info.IsResourceRequest {", To: "\tif false {"}},
		CaughtBy: []string{"TestAWriteTheLogCannotReadIsNotSent"},
		Cause:    "a_request_for_no_resource"},
	{Name: "a create with a generated name is sent", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\tif sent.generateName != \"\" && sent.name == \"\" {", To: "\t\tif false {"}},
		CaughtBy: []string{"TestAWriteTheLogCannotReadIsNotSent"},
		Cause:    "a_create_with_a_generated_name"},
	{Name: "the path of the server is not taken off", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\tparsed.URL.Path = strings.TrimPrefix(path, t.prefix)\n", To: "\n"}},
		CaughtBy: []string{"TestAServerUnderAPathIsRecorded"},
		Cause:    "the effect log cannot read the write"},
	{Name: "the log sits over the transports the config wraps", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\tvar out http.RoundTripper = effectTransport{next: rt, log: log, prefix: prefix}\n\t\tif previous != nil {\n\t\t\tout = previous(out)\n\t\t}\n\t\treturn out", To: "\t\tif previous != nil {\n\t\t\trt = previous(rt)\n\t\t}\n\t\treturn effectTransport{next: rt, log: log, prefix: prefix}"}},
		CaughtBy: []string{"TestEachRequestSentAgainIsAnEffect"},
		Cause:    "want [503 indeterminate"},
	{Name: "an effect without answer has no audit ID", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\te.AuditID = req.Header.Get(\"Audit-ID\")\n", To: "\n"}},
		CaughtBy: []string{"TestAnAttemptWithoutAnswerIsIndeterminateUnderItsID"},
		Cause:    "under its ID"},
	{Name: "a delete without a body ignores its query", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\tif deleting && sent.options == nil && e.Subresource != \"eviction\" {", To: "\tif false && deleting && sent.options == nil && e.Subresource != \"eviction\" {"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "preconditions_in_its_query"},
	{Name: "delete options are read in any case", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\treturn sigsjson.UnmarshalCaseSensitivePreserveInts(raw, s.options)", To: "\t_ = sigsjson.UnmarshalCaseSensitivePreserveInts\n\treturn json.Unmarshal(raw, s.options)"}},
		CaughtBy: []string{"TestEffectReadsWhatTheWriteSends"},
		Cause:    "in_the_wrong_case"},
	{Name: "a refused write leaves its body open", Edits: []mutationtest.Edit{
		{File: "effectlog.go", From: "\t\tif req.Body != nil {\n\t\t\t_ = req.Body.Close()\n\t\t}\n", To: "\n"}},
		CaughtBy: []string{"TestARefusedWriteClosesItsBody"},
		Cause:    "want it closed"},
	{Name: "a root stored without its UID is created again", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\terr = a.Reader.Get(ctx, client.ObjectKey{Namespace: release.Namespace, Name: name}, live)", To: "\terr = apierrors.NewNotFound(ownershipRoots.GroupResource(), name)"}},
		CaughtBy: []string{"TestRootStoredWithoutItsUIDIsAdopted"},
		Cause:    "the next pass wrote the root again"},
	{Name: "a root of another release is adopted", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tif live.Spec != want.Spec {", To: "\t\tif live.Spec != want.Spec && false {"}},
		CaughtBy: []string{"TestRootOfAnotherReleaseIsNotAdopted"},
		Cause:    "the record adopted a root of another release"},
	{Name: "an object of another owner is written", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\treturn fmt.Errorf(\"%w: %s %s/%s is not controlled by root %s\", ErrNotOwned", To: "\tif true {\n\t\treturn nil\n\t}\n\treturn fmt.Errorf(\"%w: %s %s/%s is not controlled by root %s\", ErrNotOwned"}},
		CaughtBy: []string{"TestObjectOfAnotherOwnerIsNotWritten"},
		Cause:    "want True with reason ObjectNotOwned"},
	{Name: "an object is applied with no check of its owner", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\t_, err = w.Apply(ctx, obj, FieldManagerObjects, owned)", To: "\t\t_, err = w.Apply(ctx, obj, FieldManagerObjects)\n\t\t_ = owned"}},
		CaughtBy: []string{"TestObjectOfAnotherOwnerIsNotWritten"},
		Cause:    "want True with reason ObjectNotOwned"},
	{Name: "a root's object is applied before the root's UID is on record", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tif err := a.Roots.Ready(ctx, env, name, live.UID); err != nil {\n\t\t\treturn nil, err\n\t\t}\n\t\treturn live, nil", To: "\t\treturn live, nil"}},
		CaughtBy: []string{"TestRootStoredWithoutItsUIDIsAdopted"},
		Cause:    "want the stored root's"},
	{Name: "the effects never end what an earlier pass left open", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\topen, err := a.openAttempts(ctx, release, env, w)\n\tif err != nil {\n\t\treturn reconcile.Result{}, err", To: "\topen, err := []barrier.OpenAttempt(nil), error(nil)\n\t_ = a.openAttempts\n\tif err != nil {\n\t\treturn reconcile.Result{}, err"}},
		CaughtBy: []string{"TestRootStoredWithoutItsUIDIsAdopted"},
		Cause:    "left open by the pass before"},
	{Name: "a root's UID that never reached the record is ignored", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif err := a.Roots.Ready(ctx, env, name, want.UID); err != nil {\n\t\treturn nil, err\n\t}\n\treturn want, nil", To: "\t_ = a.Roots.Ready(ctx, env, name, want.UID)\n\treturn want, nil"}},
		CaughtBy: []string{"TestNoObjectIsSentBeforeItsRootIsOnRecord"},
		Cause:    "an object was written before its root was on record"},
	{Name: "a definite answer whose resolution failed is dropped", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tfor _, ev := range barrier.Unresolved(err) {", To: "\tfor _, ev := range barrier.Unresolved(nil) {"}},
		CaughtBy: []string{"TestARefusedCreateWhoseResolutionFailedIsResolved"},
		Cause:    "attempts left open"},
	{Name: "a stalled generation goes on", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif stalledByEffects(release) {", To: "\tif stalledByEffects(release) && false {"}},
		CaughtBy: []string{"TestAStalledGenerationHasNoFurtherEffect"},
		Cause:    "a stalled generation wrote"},
	{Name: "a field another manager owns is retried", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tcase errors.Is(err, barrier.ErrFieldOwned):\n\t\t\treturn passEnd{stall: ReasonFieldOwned, cause: err}, nil, nil\n", To: ""}},
		CaughtBy: []string{"TestAFieldAnotherManagerOwnsStallsTheRevision"},
		Cause:    "want True with reason FieldOwned"},
	{Name: "the release finalizer is fenced", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: ", {Name: \"not-the-release-finalizer\", Expression: notTheReleaseFinalizerCEL}}", To: "}"}},
		CaughtBy: []string{"TestTheReconcilerPutsItsFinalizerThroughTheBarrier"},
		Cause:    "does not start with \"barrier/\""},
	{Name: "a label rides with the release finalizer", Edits: []mutationtest.Edit{
		{File: "../barrier/cleanup.go", From: "\t`(has(object.metadata.labels) ? object.metadata.labels : {}) == (has(oldObject.metadata.labels) ? oldObject.metadata.labels : {}) && ` +\n", To: ""}},
		CaughtBy: []string{"TestOtherReleaseWritesOfTheOperatorAreFenced"},
		Cause:    "finalizer added with a label without an attempt"},
	{Name: "another finalizer rides with the release finalizer", Edits: []mutationtest.Edit{
		{File: "../barrier/cleanup.go", From: "`object.metadata.finalizers.all(f, f == '", To: "`object.metadata.finalizers.all(f, true || f == '"}},
		CaughtBy: []string{"TestOtherReleaseWritesOfTheOperatorAreFenced"},
		Cause:    "finalizer added with another one without an attempt"},
	{Name: "a status-only update queues the release", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\tpredicate.GenerationChangedPredicate{},\n", To: "\t\tpredicate.ResourceVersionChangedPredicate{},\n"}},
		CaughtBy: []string{"TestReleaseChangedLetsThroughOnlyWhatIsNotTheStatus"},
		Cause:    "the operator's status write = true, want false"},
	{Name: "a status write waits for an event the filter drops", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "d.Status); err != nil {\n\t\t\treturn reconcile.Result{}, err\n\t\t}\n\t\treturn reconcile.Result{RequeueAfter: nextStep}, nil", To: "d.Status); err != nil {\n\t\t\treturn reconcile.Result{}, err\n\t\t}\n\t\treturn reconcile.Result{}, nil"}},
		CaughtBy: []string{"TestEachStepTellsWhatComesNext"},
		Cause:    "want a requeue after"},
	{Name: "a finalizer change is dropped", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\t\t\tif !slices.Equal(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers()) {", To: "\t\t\t\tif false {"}},
		CaughtBy: []string{"TestReleaseChangedLetsThroughOnlyWhatIsNotTheStatus"},
		Cause:    "the finalizer = false, want true"},
	{Name: "a label change is dropped", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\tpredicate.LabelChangedPredicate{},\n", To: ""}},
		CaughtBy: []string{"TestReleaseChangedLetsThroughOnlyWhatIsNotTheStatus"},
		Cause:    "a label = false, want true"},
	{Name: "an annotation change is dropped", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\tpredicate.AnnotationChangedPredicate{},\n", To: ""}},
		CaughtBy: []string{"TestReleaseChangedLetsThroughOnlyWhatIsNotTheStatus"},
		Cause:    "an annotation = false, want true"},
	{Name: "the mark of deletion is dropped", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\t\t\tif e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero() {", To: "\t\t\t\tif false {"}},
		CaughtBy: []string{"TestReleaseChangedTakesAReplacementAndAMarkOfDeletion"},
		Cause:    "the mark of deletion alone = false, want true"},
	{Name: "the predicate is not registered", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "builder.WithPredicates(ReleaseChanged())", To: "builder.WithPredicates()"}},
		CaughtBy: []string{"TestTheWatchAddsNoReleaseForAStatusOnlyUpdate"},
		Cause:    "a status-only update was added"},
	{Name: "a replacement of the release is dropped", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\t\t\tif e.ObjectOld.GetUID() != e.ObjectNew.GetUID() {", To: "\t\t\t\tif false {"}},
		CaughtBy: []string{"TestReleaseChangedTakesAReplacementAndAMarkOfDeletion"},
		Cause:    "another object of the name = false, want true"},
	{Name: "an open attempt asks for no other pass", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\treturn reconcile.Result{RequeueAfter: pendingRetry}, nil\n\t}\n\t// A dependent condemned on record", To: "\t\treturn reconcile.Result{}, nil\n\t}\n\t// A dependent condemned on record"}},
		CaughtBy: []string{"TestAnUnansweredRootCreateIsNotSentAgain"},
		Cause:    "want a requeue to look for its evidence again"},
	{Name: "the effects' result is dropped", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\treturn r.Effects.Apply(ctx, release)\n", To: "\t_, err := r.Effects.Apply(ctx, release)\n\treturn reconcile.Result{}, err\n"}},
		CaughtBy: []string{"TestEachStepTellsWhatComesNext"},
		Cause:    "the effects' step: {"},
	{Name: "a change of the spec is dropped", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\tpredicate.GenerationChangedPredicate{},\n", To: ""}},
		CaughtBy: []string{"TestReleaseChangedLetsThroughOnlyWhatIsNotTheStatus"},
		Cause:    "a new revision = false, want true"},
	{Name: "a confirmed revision is prepared again", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif rec.Confirmed == revision {", To: "\tif rec.Confirmed == revision && false {"}},
		CaughtBy: []string{"TestAConfirmedRevisionIsAppliedAgain"},
		Cause:    "was prepared before"},
	{Name: "a pass takes the record from another revision's candidate", Edits: []mutationtest.Edit{
		{File: "../roots/lifecycle.go", From: "\t\tif r.Candidate != 0 {\n", To: "\t\tif r.Candidate != 0 && false {\n"}},
		CaughtBy: []string{"TestALateEffectIsRefusedOnceTheRecordMovedPastItsRead"},
		Cause:    "the pass on the read of revision 1: <nil>, want another revision is being prepared"},
	{Name: "a newer revision takes the record from a superseded candidate", Edits: []mutationtest.Edit{
		{File: "../roots/lifecycle.go", From: "\t\tif r.Candidate != 0 {\n", To: "\t\tif r.Candidate != 0 && false {\n"}},
		CaughtBy: []string{"TestALateEffectHangsFromTheSupersededRevisionUntilItIsCompensated"},
		Cause:    "the pass of revision 2 while revision 1 is the candidate: <nil>, want another revision is being prepared"},
	{Name: "a later leader writes without advancing the record", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\treturn a.Writes.Advance(ctx, env, a.Generation)\n", To: "\treturn nil\n"}},
		CaughtBy: []string{"TestALaterLeaderAdvancesTheRecordAndTheEarlierOneWritesNothing", "TestALaterLeadersStatusWriteAdvancesTheRecord", "TestALaterLeaderWritesNothingWhileAnEarlierAttemptIsOpen"},
		Cause:    "the record is at generation 1"},
	{Name: "a deposed leader goes on", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcase rec.Generation > a.Generation:\n", To: "\tcase false:\n"}},
		CaughtBy: []string{"TestALaterLeaderAdvancesTheRecordAndTheEarlierOneWritesNothing", "TestADeposedLeaderWritesOnlyWhereTheNewLeaderHasNotWritten"},
		Cause:    "generation 1 is not after 2, want"},
	{Name: "a pass or a status write goes before it fences the record", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\treturn a.fence(ctx, env)\n}", To: "\treturn nil\n}"}},
		CaughtBy: []string{"TestALaterLeaderAdvancesTheRecordAndTheEarlierOneWritesNothing", "TestALaterLeadersStatusWriteAdvancesTheRecord"},
		AnyCause: []string{"the pass of leader generation 2:", "the status write of leader generation 2:"}},
	{Name: "a pass prepares a revision at or before the confirmed one", Edits: []mutationtest.Edit{
		{File: "../roots/lifecycle.go", From: "ok || revision <= r.Confirmed {", To: "ok {"}},
		CaughtBy: []string{"TestALateEffectIsRefusedOnceTheRecordMovedPastItsRead"},
		Cause:    "the pass on the read of revision 1: <nil>, want the revision was prepared before"},
	{Name: "a pass prepares again a revision it abandoned", Edits: []mutationtest.Edit{
		{File: "../roots/lifecycle.go", From: "ok || revision <= r.Confirmed {", To: "revision <= r.Confirmed {\n\t\t\t_ = ok"}},
		CaughtBy: []string{"TestALateEffectIsRefusedOnceTheRecordMovedPastItsRead"},
		Cause:    "the pass on the read of revision 2: <nil>, want the revision was prepared before"},
	{Name: "a pass writes while an attempt is open", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif len(open) > 0 {\n\t\t// An attempt with no evidence", To: "\tif len(open) > 0 && false {\n\t\t// An attempt with no evidence"}},
		CaughtBy: []string{"TestAnUnansweredRootCreateIsNotSentAgain"},
		Cause:    "the next pass: create root web-r1"},
	{Name: "an object of another root of the environment is taken over", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tref.UID == root.UID && ref.Name == root.Name {", To: "\t\t(ref.UID == root.UID || ref.UID != \"\") {"}},
		CaughtBy: []string{"TestObjectOfAnotherRootOfTheEnvironmentIsNotWritten"},
		Cause:    "want True with reason ObjectNotOwned"},
	{Name: "a pass declares the replicas of an autoscaled Deployment", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcelldelivery.LeaveReplicasToTheAutoscaler(obj, root, scaled, live)\n", To: "\t_ = live\n"}},
		CaughtBy: []string{"TestAPassLeavesTheReplicasOfAnAutoscaledDeploymentToItsAutoscaler"},
		Cause:    "the pass after the scale up stalled the release"},
	{Name: "the health read dry-runs the replicas the autoscaler owns", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tif err := a.leaveReplicas(ctx, obj, o.Root, scaled); err != nil {", To: "\t\trendered := obj.DeepCopy()\n\t\tif err := a.leaveReplicas(ctx, obj, o.Root, scaled); err != nil {"},
		{File: "effects.go", From: "append(applied[o.Root], obj.DeepCopy())", To: "append(applied[o.Root], rendered)"}},
		CaughtBy: []string{"TestAnAutoscaledComponentIsReadyAtTheReplicasOfItsAutoscaler"},
		Cause:    "want both ready"},
	{Name: "an object the API server refuses is retried", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tcase apierrors.IsInvalid(err):\n", To: "\t\tcase apierrors.IsInvalid(err) && false:\n"}},
		CaughtBy: []string{"TestAnObjectTheAPIServerRefusesStallsTheRevision"},
		Cause:    "PodDisruptionBudget.policy \"web-config\" is invalid"},
	{Name: "the cell refuses a snapshot of exactly MaxSnapshotBytes", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif len(snapshot) > cellapi.MaxSnapshotBytes {\n", To: "\tif len(snapshot) >= cellapi.MaxSnapshotBytes {\n"}},
		CaughtBy: []string{"TestTheCellKeepsASnapshotOfAtMostMaxSnapshotBytes"}, Cause: "at the limit: keep a snapshot of 524288 bytes"},
	{Name: "the cell keeps a snapshot one byte over MaxSnapshotBytes", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tif len(snapshot) > cellapi.MaxSnapshotBytes {\n", To: "\tif len(snapshot) > cellapi.MaxSnapshotBytes+1 {\n"}},
		CaughtBy: []string{"TestTheCellKeepsASnapshotOfAtMostMaxSnapshotBytes"}, Cause: "one byte over the limit: keep a snapshot of 524289 bytes"},
	{Name: "a restore reads its copy as canonical JSON", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tcanonical, err := cellapi.DecodeStoredSnapshot(raw)\n", To: "\tcanonical, err := raw, error(nil)\n"}},
		// The abandonment reads the candidate's objects on the roots it shares from its copy
		// before it restores the confirmed ones: it is the first to fail.
		CaughtBy: []string{"TestAnAbandonedCandidateIsRestoredFromAGzipCopy"}, Cause: "read its objects on the shared roots: snapshot is not valid"},
	{Name: "the dry run of a shared root declares the autoscaler's replicas", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\t\tif err := a.leaveReplicas(ctx, obj, o.Root, scaled); err != nil {\n\t\t\treturn passEnd{}, err\n\t\t}\n", To: ""}},
		CaughtBy: []string{"TestAWriteOnAnAutoscaledSharedRootLeavesTheReplicasToTheAutoscaler"}, Cause: "want it confirmed"},
	{Name: "a candidate's objects keep their base names", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tobjects = append(objects, twins...)\n\t}\n\t// The Deployment each ScaledObject scales", To: "\t\tobjects = append(objects, twins...)\n\t}\n\tobjects = snap.Objects\n\t// The Deployment each ScaledObject scales"}},
		CaughtBy: []string{"TestAChangedWorkloadIsPreparedBesideTheConfirmedOne"}, Cause: "revision 2 stalled"},
	{Name: "the routes of a candidate lead to its own instance", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "if served, ok := confirmed[r.Name]; ok && rec.Confirmed != 0 {", To: "if served, ok := confirmed[r.Name]; ok && false {"}},
		CaughtBy: []string{"TestAChangedWorkloadIsPreparedBesideTheConfirmedOne"}, Cause: "the stable route leads to Service"},
	{Name: "a candidate is confirmed whatever its outcome", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "if out.Outcome == loopruntimev1.CandidateSucceeded {\n\t\t\terr = a.Confirm(", To: "if out.Outcome != \"\" {\n\t\t\terr = a.Confirm("}},
		CaughtBy: []string{"TestAnEndedCandidateIsGivenUpAndItsRevisionStalls"}, Cause: "want nothing confirmed and no candidate"},
	{Name: "a candidate is settled on the outcome of another revision", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "out != nil && out.Revision == candidate {", To: "out != nil {"}},
		CaughtBy: []string{"TestASucceededCandidateIsConfirmedAndTakesTheTraffic"}, Cause: "on the outcome of revision 1"},
	{Name: "a new revision goes on past a candidate without its outcome", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "return reconcile.Result{}, candidate != release.Spec.Revision, nil", To: "return reconcile.Result{}, false, nil"}},
		CaughtBy: []string{"TestACandidateTheSpecMovedPastHoldsTheRecord"}, Cause: "settle let a new revision go on"},
	{Name: "the reconciler admits before it settles", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\tif res, done, err := r.Effects.Settle(ctx, release); err != nil || done {\n\t\treturn res, err\n\t}\n", To: "\tif release.Status.Intent != nil && release.Status.Intent.Revision == release.Spec.Revision {\n\t\tif res, done, err := r.Effects.Settle(ctx, release); err != nil || done {\n\t\t\treturn res, err\n\t\t}\n\t}\n"}},
		CaughtBy: []string{"TestTheReconcilerSettlesBeforeItAdmitsTheNextRevision"}, Cause: "want revision 1 given up before revision 2 is admitted"},
	{Name: "an ended revision is applied", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "	} else if why != \"\" {\n", To: "	} else if why != \"\" && false {\n"}},
		CaughtBy: []string{"TestAnEndedCandidateIsGivenUpAndItsRevisionStalls", "TestARevisionEndedBeforeItWasPreparedIsNeverPrepared"}, Cause: "RevisionEnded"},
	{Name: "a revision ended before it was prepared is prepared", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "out.Revision == revision && out.Outcome != loopruntimev1.CandidateSucceeded {", To: "out.Revision == revision && false {"}},
		CaughtBy: []string{"TestARevisionEndedBeforeItWasPreparedIsNeverPrepared"}, Cause: "RevisionEnded"},
	{Name: "a settled candidate waits for a resync", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\treturn reconcile.Result{RequeueAfter: nextStep}, true, nil\n}\n\n// ended is", To: "\treturn reconcile.Result{}, true, nil\n}\n\n// ended is"}},
		CaughtBy: []string{"TestASettledCandidateQueuesItsReleaseAgain"}, Cause: "asked for no other pass"},
	{Name: "the record's revisions are never written on the status", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tst := *release.Status.DeepCopy()\n\tst.ConfirmedRevision, st.CandidateRevision = rec.Confirmed, rec.Candidate\n", To: "\tst := *release.Status.DeepCopy()\n\t_ = rec\n"}},
		CaughtBy: []string{"TestTheStatusRestatesTheRevisionsOfTheRecord"}, Cause: "want the record's"},
	{Name: "a settlement restates the record over the release read before it", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\treturn a.publishRevisions(ctx, live, rec)\n", To: "\t\t_ = live\n\t\treturn a.publishRevisions(ctx, release, rec)\n"}},
		CaughtBy: []string{"TestARefusedSettlementIsRetriedAndNeverGivesUpTheCandidate"}, Cause: "the apply follows"},
	{Name: "the status names the confirmation before the record holds it", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tif out.Outcome == loopruntimev1.CandidateSucceeded {\n\t\t\terr = a.Confirm(", To: "\t\tif out.Outcome == loopruntimev1.CandidateSucceeded {\n\t\t\tearly := rec\n\t\t\tearly.Confirmed, early.Candidate = candidate, 0\n\t\t\tif _, _, err := a.publishRevisions(ctx, release, early); err != nil {\n\t\t\t\treturn reconcile.Result{}, true, err\n\t\t\t}\n\t\t\terr = a.Confirm("}},
		CaughtBy: []string{"TestTheStatusNeverNamesARevisionTheRecordDoesNotHold"}, Cause: "after the record refused the confirmation"},
	{Name: "a status behind the record is left behind", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif restatesRecord(release, rec) != nil {", To: "\tif false && restatesRecord(release, rec) != nil {"}},
		CaughtBy: []string{"TestAStatusBehindTheRecordHoldsEveryEffect"}, Cause: "before the status"},
	{Name: "the pass that prepares a candidate leaves it off the status", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\trestated, err := a.restate(ctx, release, &st)\n", To: "\trestated, err := false, error(nil)\n\t_ = a.restate\n"}},
		CaughtBy: []string{"TestTheStatusRestatesTheRevisionsOfTheRecord"}, Cause: "revision 1 prepared"},
	{Name: "a pass with no component to certify leaves the prepared candidate off the status", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\t\treturn a.restateAfter(ctx, release)\n", To: "\t\treturn reconcile.Result{}, nil\n"}},
		CaughtBy: []string{"TestARevisionWithNoComponentIsNamedByThePassThatPreparesIt"}, Cause: "once revision 1 is prepared"},
	{Name: "the pass that names the prepared candidate waits for the health read", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\tif restated {\n\t\treturn reconcile.Result{RequeueAfter: nextStep}, nil\n\t}\n", To: "\t_ = restated\n"}},
		CaughtBy: []string{"TestThePassThatNamesThePreparedCandidateAsksForTheNextAtOnce"}, Cause: "asked for the next pass after"},
	{Name: "a stall leaves the prepared candidate off the status", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tchanged, err := a.restate(ctx, release, &st)\n\tif err != nil {\n\t\treturn reconcile.Result{}, err\n\t}\n\tchanged = setCondition(", To: "\tchanged := false\n\tchanged = setCondition("}},
		CaughtBy: []string{"TestAStallAfterThePreparationNamesTheCandidate"}, Cause: "after the stall"},
	{Name: "a restatement that waits for an open attempt fails the pass", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcase errors.Is(err, barrier.ErrAttemptPending), errors.Is(err, barrier.ErrHandBackIncomplete):\n\t\t// An attempt of a pass before", To: "\tcase false:\n\t\t// An attempt of a pass before"}},
		CaughtBy: []string{"TestRestatingTheRecordWaitsForAnOpenAttemptWithoutAnError"}, Cause: "want a wait"},
	{Name: "a revision another manager owns is restated over and over", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcase len(owners) > 0:\n\t\treturn a.refuseForeignRevisions", To: "\tcase false:\n\t\treturn a.refuseForeignRevisions"}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "for the controller's backoff"},
	{Name: "the managers of the revisions are not read", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tif owned {\n\t\t\towners = append(owners, e.Manager)", To: "\t\tif false && owned {\n\t\t\towners = append(owners, e.Manager)"}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "for the controller's backoff"},
	{Name: "only the candidate's managers are read", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tfor _, field := range projectionFields {\n\t\t\tif _, ok := fields.Status[\"f:\"+field]; ok {", To: "\t\tfor _, field := range projectionFields[1:] {\n\t\t\tif _, ok := fields.Status[\"f:\"+field]; ok {"}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "confirmedRevision"},
	{Name: "the refusal drops the revision the operator still owns", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif foreign[\"confirmedRevision\"] {\n\t\tst.ConfirmedRevision = 0\n\t}\n\tif foreign[\"candidateRevision\"] {\n\t\tst.CandidateRevision = 0\n\t}\n", To: "\tst.ConfirmedRevision, st.CandidateRevision = 0, 0\n"}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "after the refusal"},
	{Name: "the condition outlives the other manager", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tmeta.RemoveStatusCondition(&st.Conditions, TypeRevisionFieldsOwned)\n", To: "\n"}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "50 passes in a row on one event"},
	{Name: "a revision left with no manager is never removed", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\tif *sent[field] == 0 && held[field] != 0 && !ownsRevision(release, field) {", To: "\t\tif false {"}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "50 passes in a row"},
	{Name: "a superseded read with nothing to certify fails the pass", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcase errors.Is(err, barrier.ErrApplyConflict):\n\t\treturn reconcile.Result{RequeueAfter: nextStep}, nil\n\tcase err != nil:\n\t\treturn reconcile.Result{}, err\n\t}\n\treturn reconcile.Result{RequeueAfter: nextStep}, nil\n}", To: "\tcase err != nil:\n\t\treturn reconcile.Result{}, err\n\t}\n\treturn reconcile.Result{RequeueAfter: nextStep}, nil\n}"}},
		CaughtBy: []string{"TestALateEffectHangsFromTheSupersededRevisionUntilItIsCompensated"}, Cause: "the pass on the read of revision 1"},
	{Name: "a superseded read with nothing to certify ends the pass as settled", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcase errors.Is(err, barrier.ErrApplyConflict):\n\t\treturn reconcile.Result{RequeueAfter: nextStep}, nil\n\tcase err != nil:", To: "\tcase errors.Is(err, barrier.ErrApplyConflict):\n\t\treturn reconcile.Result{}, nil\n\tcase err != nil:"}},
		CaughtBy: []string{"TestALateEffectHangsFromTheSupersededRevisionUntilItIsCompensated"}, Cause: "ask for the next pass at once"},
	{Name: "the refusal sends the fields another manager owns", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif foreign[\"confirmedRevision\"] {", To: "\tif false && foreign[\"confirmedRevision\"] {"},
		{File: "effects.go", From: "\tif foreign[\"candidateRevision\"] {", To: "\tif false && foreign[\"candidateRevision\"] {"}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "after the refusal, want it left to someone-else alone"},
	{Name: "a status at the record's revisions keeps the condition", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcase meta.FindStatusCondition(release.Status.Conditions, TypeRevisionFieldsOwned) != nil:", To: "\tcase false:"}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "once that manager's fields are gone, want it ended"},
	{Name: "a release being deleted is held for another manager's revision", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tcase len(owners) > 0 && release.DeletionTimestamp != nil:\n", To: "\tcase false:\n"}},
		CaughtBy: []string{"TestAReleaseBeingDeletedGoesOnPastAnotherManagersRevision"}, Cause: "reconcile"},
	{Name: "the refusal asks for the next pass at once", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\treturn reconcile.Result{}, true, fmt.Errorf(\"release %s/%s: %w: %s\"", To: "\treturn reconcile.Result{RequeueAfter: nextStep}, true, fmt.Errorf(\"release %s/%s: %w: %s\""}},
		CaughtBy: []string{"TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt"}, Cause: "want the backoff of its error alone"},
	{Name: "a release being deleted is not restated", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\tif res, done, err := r.Effects.Settle(ctx, release); err != nil || done {\n\t\treturn res, err\n\t}\n", To: "\tif release.DeletionTimestamp == nil {\n\t\tif res, done, err := r.Effects.Settle(ctx, release); err != nil || done {\n\t\t\treturn res, err\n\t\t}\n\t}\n"}},
		CaughtBy: []string{"TestAReleaseBeingDeletedRestatesTheRecord"}, Cause: "on the release being deleted"},
	{Name: "a release being deleted settles its candidate", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif release.DeletionTimestamp != nil {\n\t\treturn reconcile.Result{}, false, nil\n\t}\n\tcandidate := rec.Candidate", To: "\tcandidate := rec.Candidate"}},
		CaughtBy: []string{"TestAReleaseBeingDeletedSettlesNothing"}, Cause: "after the outcome of a release being deleted"},
	{Name: "the record's revisions count toward the status schema", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\tprojected := withoutProjections(st)\n", To: "\tprojected := map[string]any{}\n"}},
		CaughtBy: []string{"TestTheRecordsRevisionsCountTowardNoSchema"}, Cause: "under schema 1"},
	{Name: "the operator shares the agent's outcome", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "	status.CandidateOutcome = nil\n", To: "\n"}},
		CaughtBy: []string{"TestTheOperatorNeverWritesTheAgentsOutcome"}, Cause: "manages candidateOutcome"},
	{Name: "an outcome the agent records queues nothing", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "				return candidateOutcomeChanged(e.ObjectOld, e.ObjectNew)", To: "				return false"}},
		CaughtBy: []string{"TestAnOutcomeTheAgentRecordsQueuesTheRelease"}, Cause: "dropped the update"},
	{Name: "a pass that wrote every object is not recorded", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif err := a.Roots.Written(ctx, env, a.Generation, release.Spec.Revision, components); err != nil {", To: "\tif err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestTheRecordFollowsTheRevisionThatWroteASharedRootLast"}, Cause: "after the pass of revision 2 the record says revision 1"},
	{Name: "the restore of an abandonment is not recorded", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\t\tif len(sharedRoots(rec)) > 0 {\n\t\t\tif err := a.restored(", To: "\t\tif false {\n\t\t\tif err := a.restored("}},
		CaughtBy: []string{"TestTheRecordFollowsTheRevisionThatWroteASharedRootLast"}, Cause: "after the restore of revision 1 the record says revision 2"},
	{Name: "a replaced routes root waits for the probe", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "\tcase len(decide) > 0 && decide[0].routing:\n", To: "\tcase false:\n"}},
		CaughtBy: []string{"TestAReplacedRoutesRootGoesBeforeTheInstanceItLeadsTo"}, Cause: "want Retiring before any probe"},
	{Name: "an instance is decided while a replaced IngressRoute is still there", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "\tcase len(end) > 0 && end[0].routing:\n", To: "\tcase false:\n"}},
		CaughtBy: []string{"TestAReplacedRoutesRootGoesBeforeTheInstanceItLeadsTo"}, Cause: "want Terminating before the instance is decided"},
	{Name: "no root leads routes", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "routing: err == nil && routingUnits[root.Spec.Unit]}", To: "routing: false}"}},
		CaughtBy: []string{"TestAReplacedRoutesRootGoesBeforeTheInstanceItLeadsTo"}, Cause: "want Retiring before any probe"},
	{Name: "the retirement of a given up candidate reads its copy as canonical JSON", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "\tsnap, err := parseStoredSnapshot(raw)\n\tif err != nil {\n\t\treturn reconcile.Result{}, fmt.Errorf(\"the copy of the confirmed revision", To: "\tsnap, err := celldelivery.ParseSnapshot(raw)\n\tif err != nil {\n\t\treturn reconcile.Result{}, fmt.Errorf(\"the copy of the confirmed revision"}},
		CaughtBy: []string{"TestTheRootsOfAGivenUpCandidateAreRetiredWhileItsRevisionHasEnded"}, Cause: "the copy of the confirmed revision 1"},
	{Name: "a refused first revision retires nothing", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "\tif rec.Confirmed == 0 {\n\t\treturn a.retireUnused(ctx, release, rec, nil, nil)\n\t}", To: "\tif rec.Confirmed == 0 {\n\t\treturn reconcile.Result{}, nil\n\t}"}},
		CaughtBy: []string{"TestARefusedFirstRevisionIsNoLongerServed"}, Cause: "an IngressRoute still leads to"},
	{Name: "an instance is retired with no probe while a revision is confirmed", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "\t\tif rec.Confirmed != 0 {\n\t\t\tif converged, res, err := a.routesConverged(", To: "\t\tif false {\n\t\t\tif converged, res, err := a.routesConverged("}},
		CaughtBy: []string{"TestTheReplacedInstanceIsRetiredOnlyOnceTheRouteServesTheNewOne", "TestNoProbeRetiresNothing"},
		Cause:    "want Retained"},
	{Name: "a refused first revision is said to be served by every router", Edits: []mutationtest.Edit{
		{File: "routeprobe.go", From: "\t\tif rec.Confirmed != 0 {\n\t\t\tif converged, res, err := a.routesConverged(", To: "\t\tif true {\n\t\t\tif converged, res, err := a.routesConverged("}},
		CaughtBy: []string{"TestARefusedFirstRevisionIsNoLongerServed"}, Cause: "has RouteConverged True"},
	{Name: "the record of a restore reads the copy as canonical JSON", Edits: []mutationtest.Edit{
		{File: "restore.go", From: "\tsnap, err := parseStoredSnapshot(raw)\n\tif err != nil {\n\t\treturn err\n\t}\n\tif err := a.Roots.Written(", To: "\tsnap, err := celldelivery.ParseSnapshot(raw)\n\tif err != nil {\n\t\treturn err\n\t}\n\tif err := a.Roots.Written("}},
		CaughtBy: []string{"TestAnAbandonedCandidateIsRestoredFromAGzipCopy"}, Cause: "abandon revision 2 over a gzip copy"},
	{Name: "a given up candidate retires nothing", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\treturn a.retireConfirmed(ctx, release)\n\t}\n", To: "\t\treturn reconcile.Result{}, nil\n\t}\n"}},
		CaughtBy: []string{"TestTheRootsOfAGivenUpCandidateAreRetiredWhileItsRevisionHasEnded", "TestTheRootsOfACandidateStalledByItsEffectsAreRetiredOnceItIsGivenUp"},
		Cause:    "workload root Retained"},
	{Name: "only an ended revision retires its candidate's roots", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\treturn a.retireConfirmed(ctx, release)\n\t}\n",
			To: "\t\tif c := meta.FindStatusCondition(release.Status.Conditions, loopruntimev1.TypeStalled); c.Reason != ReasonRevisionEnded {\n\t\t\treturn reconcile.Result{}, nil\n\t\t}\n\t\treturn a.retireConfirmed(ctx, release)\n\t}\n"}},
		CaughtBy: []string{"TestTheRootsOfACandidateStalledByItsEffectsAreRetiredOnceItIsGivenUp"},
		Cause:    "a pass of the given up revision 2 leaves its workload root Retained"},
	// The preview twin of a candidate's own instance (#1967).
	{Name: "no twin is derived", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif a.PreviewPort != \"\" {\n\t\ttwins, err :=", To: "\tif false {\n\t\ttwins, err :="}},
		CaughtBy: []string{"TestACandidateWithAnInstanceOfItsOwnIsProvenThroughItsPreviewTwin"}, Cause: "no pass recorded the component of revision 2 as wanted"},
	{Name: "a twin is derived without the preview port", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif a.PreviewPort != \"\" {\n\t\ttwins, err :=", To: "\tif true {\n\t\ttwins, err :="}},
		CaughtBy: []string{"TestNoPreviewPortWritesNoTwin"}, Cause: "preview twins without a preview port"},
	{Name: "the candidate's proof is bound to the stable routes", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "p.Serving[r.Name] != p.Roots[r.Name] && len(twins) > 0 {", To: "p.Serving[r.Name] != p.Roots[r.Name] && false {"}},
		CaughtBy: []string{"TestACandidateWithAnInstanceOfItsOwnIsProvenThroughItsPreviewTwin"}, Cause: "proof was bound to the routes"},
	{Name: "a candidate is never proven through its twin", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\tif candidate && (previewPort == \"\" || ", To: "\tif candidate && (true || "}},
		CaughtBy: []string{"TestACandidateWithAnInstanceOfItsOwnIsProvenThroughItsPreviewTwin"}, Cause: "no pass recorded the component of revision 2 as wanted"},
	{Name: "a candidate is proven through the stable route", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\tif candidate {\n\t\tserved, err = PreviewRoutes(", To: "\tif false {\n\t\tserved, err = PreviewRoutes("}},
		CaughtBy: []string{"TestACandidateWithAnInstanceOfItsOwnIsProvenThroughItsPreviewTwin"}, Cause: "no pass recorded the component of revision 2 as wanted"},
	{Name: "a twin is asked for the revision of the instance the stable route leads to", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "\t\tif preview {\n\t\t\tserving = p.Roots[w]\n\t\t}", To: "\t\tif false {\n\t\t\tserving = p.Roots[w]\n\t\t}"}},
		CaughtBy: []string{"TestATwinIsAskedForTheRevisionOfItsInstance", "TestACandidateWithAnInstanceOfItsOwnIsProvenThroughItsPreviewTwin"}, Cause: "preview routes"},
	{Name: "a twin is asked with no instance header", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "served.Port, served.Instance = port, celldelivery.InstanceID(serving)", To: "served.Port = port"}},
		CaughtBy: []string{"TestACandidateWithAnInstanceOfItsOwnIsProvenThroughItsPreviewTwin", "TestATwinIsAskedForTheRevisionOfItsInstance"}, Cause: "no pass recorded the component of revision 2 as wanted"},
	{Name: "a twin is asked on the websecure port", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "served.Port, served.Instance = port, celldelivery.InstanceID(serving)", To: "served.Instance = celldelivery.InstanceID(serving)"}},
		CaughtBy: []string{"TestACandidateWithAnInstanceOfItsOwnIsProvenThroughItsPreviewTwin", "TestATwinIsAskedForTheRevisionOfItsInstance"}, Cause: "no pass recorded the component of revision 2 as wanted"},
	{Name: "a twin of another instance is proven", Edits: []mutationtest.Edit{
		{File: "served_routes.go", From: "\t\t\tif preview && instance != celldelivery.InstanceID(p.Roots[workload]) {", To: "\t\t\tif false {"}},
		CaughtBy: []string{"TestATwinOfAnotherInstanceIsNotProvable"}, Cause: "want ErrRouteNotProvable"},
	{Name: "a revision with no root is never certified", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "a.certify(ctx, release, long, len(snap.Roots) == 0)", To: "a.certify(ctx, release, long, false)"}},
		CaughtBy: []string{"TestAnEmptyRevisionWithoutActivationRetiresNothing", "TestAConfirmedEmptyRevisionRetiresEveryRootOfTheOneBefore"},
		Cause:    "want True/Empty"},
	{Name: "an empty revision is Empty with a component observed", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tif len(st.Components) > 0 {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestAnEmptyRevisionIsReadyAsEmpty"}, Cause: "want False/ComponentsNotReady"},
	{Name: "an empty revision is Empty on a status of another intent", Edits: []mutationtest.Edit{
		{File: "state.go", From: "func emptyCertification(r *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus) (metav1.ConditionStatus, string, string) {\n\tif status, reason, message, current := intentCurrent(r, st); !current {", To: "func emptyCertification(r *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus) (metav1.ConditionStatus, string, string) {\n\tif status, reason, message, current := intentCurrent(r, st); false && !current {"}},
		CaughtBy: []string{"TestAnEmptyRevisionIsReadyAsEmpty"}, Cause: "want False/"},
	{Name: "a paused component is Paused without the chain's certification", Edits: []mutationtest.Edit{
		{File: "scalechain.go", From: "\tif !c.recorded(loopruntimev1.ComponentPaused) {\n", To: "\tif false && !c.recorded(loopruntimev1.ComponentPaused) {\n"}},
		CaughtBy: []string{"TestAPausedComponentIsPausedOnlyOnceTheChainCertifiesThePause"}, Cause: "want PauseNotCertified"},
	{Name: "a paused component is Paused with a pod left", Edits: []mutationtest.Edit{
		{File: "scalechain.go", From: "\t} else if pod != \"\" {\n", To: "\t} else if false {\n"}},
		CaughtBy: []string{"TestAPausedComponentWithAPodLeftIsNotPaused"}, Cause: "want PausedPodsRemain"},
	{Name: "a paused component is Paused with its route elsewhere", Edits: []mutationtest.Edit{
		{File: "scalechain.go", From: "\t\tif !routesOnlyTo(r, cellapi.PausedServiceName) {\n", To: "\t\tif false {\n"}},
		CaughtBy: []string{"TestAPausedComponentWhoseRouteLeadsElsewhereStalls"}, Cause: "want Stalled as RouteNotPaused"},
	{Name: "a paused component is read as a running one", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "\tcase paused:\n\t\t\trule = pauseRuleOf{applier: a}\n", To: "\tcase paused && false:\n\t\t\trule = pauseRuleOf{applier: a}\n"}},
		CaughtBy: []string{"TestAPausedComponentIsPausedOnlyOnceTheChainCertifiesThePause"}, Cause: "want PauseNotCertified"},
	{Name: "a scaled component is Ready on a floor nobody certified", Edits: []mutationtest.Edit{
		{File: "componenthealth.go", From: "floor, uncertified, err := r.applier.floorRule(ctx, c, exp.MinReplicas)", To: "floor, uncertified, err := exp.MinReplicas, (*health.Result)(nil), error(nil)"}},
		CaughtBy: []string{"TestAResumedComponentIsReadyOnlyOnceTheChainCertifiesItsFloor"}, Cause: "want FloorNotCertified"},
	{Name: "a scaled component is Ready without a scale chain", Edits: []mutationtest.Edit{
		{File: "scalechain.go", From: "\tif a.Scale == nil {\n\t\tres.Status, res.Reason = health.StatusUnknown, health.ReasonScaleChainUnconfigured", To: "\tif a.Scale == nil {\n\t\treturn floor, nil, nil\n\t\tres.Status, res.Reason = health.StatusUnknown, health.ReasonScaleChainUnconfigured"}},
		CaughtBy: []string{"TestWithoutAScaleChainAScaledComponentIsUnknown"}, Cause: "want Unknown as ScaleChainUnconfigured"},
	{Name: "a paused revision is not certified", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\t\tcase obs[0].State == loopruntimev1.ComponentPaused:\n\t\t\tpaused++\n", To: ""}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision", "TestAPausedComponentIsPausedOnlyOnceTheChainCertifiesThePause"}, Cause: "AllComponentsCertified"},
	{Name: "a revision that pauses part of the environment is certified", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tcase paused == len(declared):\n", To: "\tcase paused > 0:\n"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"}, Cause: "a server paused and its worker ready"},
	{Name: "a namespace is left without its platform Services", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\tif err := a.platformServices(ctx, w, release); errors.Is(err, ErrPlatformServiceTaken) {", To: "\tif err := error(nil); errors.Is(err, ErrPlatformServiceTaken) {"}},
		CaughtBy: []string{"TestTheFirstRevisionLeavesThePlatformServicesInItsNamespace"}, Cause: "not found"},
	{Name: "a scaled root is created by the apply", Edits: []mutationtest.Edit{
		{File: "scalechain.go", From: "\tif a.Scale == nil || obj.GetKind() != \"Deployment\" || scaled[o.Root] != obj.GetName() {", To: "\tif true {"}},
		CaughtBy: []string{"TestAPausedRootIsCreatedAtZeroAndStaysThere"}, Cause: "want 0"},
	{Name: "an apply keeps replicas a scale moved since its read", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "\t\t\tif err := a.ownedOrTaken(ctx, live, root); err != nil || !keeps {", To: "\t\t\tif err := a.ownedOrTaken(ctx, live, root); err != nil || true {"}},
		CaughtBy: []string{"TestAScaleBetweenTheReadAndTheApplyIsNotTakenBack", "TestARestoreDoesNotTakeBackAScaleBetweenItsReadAndItsWrite"}, AnyCause: []string{"the release stalled", "want the HPA's 2", "the restore ended on the replicas"}},
	{Name: "a pass reads no live replicas of a Deployment the revision does not scale", Edits: []mutationtest.Edit{
		{File: "effects.go", From: "func (a *Applier) leaveReplicas(ctx context.Context, obj *unstructured.Unstructured, root string, scaled map[string]string) error {\n\tif obj.GetKind() != \"Deployment\" {", To: "func (a *Applier) leaveReplicas(ctx context.Context, obj *unstructured.Unstructured, root string, scaled map[string]string) error {\n\tif scaled[root] != obj.GetName() || obj.GetKind() != \"Deployment\" {"}},
		CaughtBy: []string{"TestARestoreFromTheScaleChainToTheRevisionBeforeIt"}, Cause: "FieldOwned"},
}

func TestMutationsAreCaught(t *testing.T) {
	// The reconciler tests share one API server per run; one mutant at a time keeps the
	// runs from competing for the runner's CPUs.
	mutationtest.RunWith(t, mutationtest.Config{Parallel: 1}, mutants)
}
