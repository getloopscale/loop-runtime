// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each mutant breaks one guard in the production code; the tests named must fail with it.
// They share the kind cell, so they run one at a time, each against its own webhooks.
var mutants = []mutationtest.Mutant{
	// The trace of apply-design-mutant-draininstalled.cfg: no probe, so the operator retires
	// revision 1's instance while a router replica still sends it the requests.
	{Name: "the operator retires an instance a router still leads to", Edits: []mutationtest.Edit{
		{File: "../releaseapply/routeprobe.go", From: "if converged, res, err := a.routesConverged(ctx, release, served, servedErr); !converged || err != nil {",
			To: "if converged, res, err := true, (reconcile.Result{}), error(nil); !converged || err != nil {"}},
		CaughtBy: []string{"TestTheReplacedInstanceStaysWhileARouterLeadsToIt"},
		Cause:    "still serves it, want Retained"},
	// Once revision 2 is confirmed, every pass restates the record: the operator would never
	// apply the route the confirmation moves, and the harness's bounded passes must say so.
	// Revision 1 still prepares, so the test reaches the confirmation.
	{Name: "every pass restates the record and applies nothing", Edits: []mutationtest.Edit{
		{File: "../releaseapply/effects.go", From: "\tif restatesRecord(release, rec) != nil {\n\t\treturn a.publishRevisions(ctx, release, rec)\n\t}\n",
			To: "\tif restatesRecord(release, rec) != nil || rec.Confirmed > 1 {\n\t\treturn a.publishRevisions(ctx, release, rec)\n\t}\n"}},
		CaughtBy: []string{"TestTheReplacedInstanceStaysWhileARouterLeadsToIt"},
		Cause:    "did not converge within 3 passes"},
	// A restatement that asks for no next pass: the route would move only on a later event.
	{Name: "a restatement asks for no next pass", Edits: []mutationtest.Edit{
		{File: "../releaseapply/effects.go", From: "\treturn reconcile.Result{RequeueAfter: nextStep}, true, nil\n}\n\n// ended is why",
			To: "\treturn reconcile.Result{}, true, nil\n}\n\n// ended is why"}},
		CaughtBy: []string{"TestTheReplacedInstanceStaysWhileARouterLeadsToIt"},
		Cause:    "asked for no next pass"},
	{Name: "the barrier is registered for the core group only", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: `writes := admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*", "*/" + statusSubresource}, Scope: &namespaced}`,
			To: `writes := admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"*"}, Resources: []string{"*", "*/" + statusSubresource}, Scope: &namespaced}`}},
		CaughtBy: []string{"TestEveryOperatorWriteReachesTheBarrier", "TestAnalysisRunNeverOutlivesDeletion"},
		Cause:    "an AnalysisRun without an attempt was not refused by the barrier"},
	{Name: "the barrier selects namespaces by the environment label", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: "selector := &metav1.LabelSelector{}",
			To: "selector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: EnvironmentLabel, Operator: metav1.LabelSelectorOpExists}}}"}},
		CaughtBy: []string{"TestEveryOperatorWriteReachesTheBarrier"},
		Cause:    "in a namespace without the environment label was not refused by the barrier"},
	{Name: "the barrier fences the platform namespace", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: "if len(platform) > 0 {", To: "if len(platform) > 0 && false {"}},
		CaughtBy: []string{"TestEveryOperatorWriteReachesTheBarrier"},
		Cause:    "the barrier refused the operator's write in the platform namespace"},
	// A policy that accepts every Certificate is never proven loaded, so the harness stops at
	// its probe; this mutant keeps refusing the probe and lets a Secret's name prefix through.
	{Name: "the exclusive issuer policy matches the Secret by prefix", Edits: []mutationtest.Edit{
		{File: "../issuance/policy.go", From: `Expression: "object.spec.secretName == object.metadata.name",`,
			To: `Expression: "object.metadata.name.startsWith(object.spec.secretName)",`}},
		CaughtBy: []string{"TestEachCertificateWritesItsOwnSecret"},
		Cause:    "Secret web was overwritten by Certificate web-copy"},
	{Name: "a root is retired with a dependent write pending", Edits: []mutationtest.Edit{
		{File: "../roots/retire.go", From: "if a, ok := dependentPending(b, r.Namespace, root); ok {", To: "if a, ok := dependentPending(b, r.Namespace, root); ok && false {"}},
		CaughtBy: []string{"TestRenewalDuringRetirementNeverOutlivesItsRoot"},
		Cause:    "was decided while write"},
	{Name: "the barrier admits a dependent of a root that is not live", Edits: []mutationtest.Edit{
		{File: "../roots/owners.go", From: "if root.State == StatePreparing || root.State == StateRetained {", To: "if true {"}},
		CaughtBy: []string{"TestRenewalDuringRetirementNeverOutlivesItsRoot"},
		Cause:    "naming the gone root"},
	{Name: "the deletions webhook selects namespaces by their labels", Edits: []mutationtest.Edit{
		{File: "../barrier/webhook.go", From: "NamespaceSelector: &metav1.LabelSelector{},\n\t\tMatchConditions:   outside,", To: "NamespaceSelector: selector,\n\t\tMatchConditions:   outside,"}},
		CaughtBy: []string{"TestObjectStoredInAGoneNamespaceCanBeDeleted"},
		Cause:    "the administrator's DELETE of the orphan in the gone namespace"},
	{Name: "a root is retired while a router replica still routes to it", Edits: []mutationtest.Edit{
		{File: "../roots/retire.go", From: "if err := s.Drained(ctx, r.Namespace, root); err != nil {", To: "if err := s.Drained(ctx, r.Namespace, root); err != nil && false {"}},
		CaughtBy: []string{"TestRetirementWaitsForEveryRouterInstall"},
		Cause:    "was decided while router"},
	{Name: "the barrier admits a route to a retiring root", Edits: []mutationtest.Edit{
		{File: "../roots/owners.go", From: "return LiveRoutes(b, a)", To: "return nil"}},
		CaughtBy: []string{"TestRetirementWaitsForEveryRouterInstall"},
		Cause:    "the barrier did not refuse a route to the retiring"},
	{Name: "a root is retired with a websocket to it open", Edits: []mutationtest.Edit{
		{File: "../routes/drain.go", From: "return r.idle(ctx, namespace, root)", To: "return nil"}},
		CaughtBy: []string{"TestRetirementWaitsForRequestsInFlight"},
		Cause:    "was decided while a websocket to it is open"},
	{Name: "the stats policy admits every pod of the operator's namespace", Edits: []mutationtest.Edit{
		{File: "../routes/sidecar.go", From: "PodSelector:       &metav1.LabelSelector{MatchLabels: readerPods},", To: "PodSelector:       &metav1.LabelSelector{},"}},
		CaughtBy: []string{"TestOnlyTheOperatorReadsTheSidecarStats"},
		Cause:    "without the operator's labels still reads"},
	{Name: "the stats policy admits every port", Edits: []mutationtest.Edit{
		{File: "../routes/sidecar.go", From: "Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},", To: "Ports: nil,"},
		{File: "../routes/sidecar.go", From: "port := intstr.FromInt32(SidecarStatsPort)", To: "_, _ = tcp, intstr.FromInt32(SidecarStatsPort)"}},
		CaughtBy: []string{"TestOnlyTheOperatorReadsTheSidecarStats"},
		Cause:    "the policy admits more than the stats port"},
	{Name: "the stats port passes every path to the admin", Edits: []mutationtest.Edit{
		{File: "../routes/sidecar.go", From: "                            path: %[5]s\n", To: "                            prefix: \"/\" # %[5]s\n"}},
		CaughtBy: []string{"TestOnlyTheOperatorReadsTheSidecarStats"},
		Cause:    "the admin is reachable from the pod network"},
	// The code before the guard: the resourceVersion of the HPA's write does not keep the pause.
	{Name: "the guard admits every change of replicas", Edits: []mutationtest.Edit{
		{File: "../scalebounds/admission.go", From: "\tif after < b.Min || after > b.Max {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestLateAutoscalerWriteCannotLeaveThePause"},
		// The test requires the HPA controller's retry during the pause, and the mutant admits
		// it.
		Cause: "the guard admitted the HPA's retry"},
	{Name: "a root created during the pause starts with its ScaledObject running", Edits: []mutationtest.Edit{
		{File: "../scalebounds/pause.go", From: "\tannotations[PausedReplicasAnnotation] = \"0\"\n\tso.SetAnnotations(annotations)\n\treturn nil\n}", To: "\tso.SetAnnotations(annotations)\n\treturn nil\n}"},
		{File: "../scalebounds/pause.go", From: "paused && (err != nil || !ok || count != 0) {", To: "paused && (err != nil || !ok || count != 0) && false {"}},
		CaughtBy: []string{"TestRootCreatedDuringThePauseNeverStarts"},
		Cause:    "the root created during the pause has"},
	{Name: "CreateRoot creates the ScaledObject before its Deployment", Edits: []mutationtest.Edit{
		{File: "../scalebounds/pause.go", From: "\tif _, err := p.Writer.Create(ctx, dep); err != nil {\n", To: "\tif _, err := p.Writer.Create(ctx, so); err != nil {\n\t\treturn fmt.Errorf(\"scalebounds: create ScaledObject first: %w\", err)\n\t}\n\tif _, err := p.Writer.Create(ctx, dep); err != nil {\n"}},
		CaughtBy: []string{"TestRootWithACPUTriggerIsCreated"},
		Cause:    "CreateRoot of a root with a CPU trigger"},
	// The cell before External Secrets joined the fenced controllers: the namespace exclusion
	// lets it write, and the barrier never sees its writes.
	{Name: "the barrier does not fence External Secrets", Edits: []mutationtest.Edit{
		{File: "harness_test.go", From: "\t\tControllers: fencedControllers,\n\t\tRecord:", To: "\t\tControllers: []string{certManagerUser},\n\t\tRecord:"},
		{File: "harness_test.go", From: `barrier.ControllerWebhook(url("/barrier"), fencedControllers)`, To: `barrier.ControllerWebhook(url("/barrier"), []string{certManagerUser})`}},
		CaughtBy: []string{"TestExternalSecretsCannotWriteAfterTheBarrierCloses"},
		Cause:    "again after the barrier closed"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.RunWith(t, mutationtest.Config{Tags: []string{"kind"}, Parallel: 1, MutantTimeout: 4 * time.Minute}, mutants)
}

// sequenceMutants break the property in the operator the release sequence tests run: in the
// production effects, or in its retirement.
// They run in a kind cell of their own, with those tests (operator-apply-kind.yml, shard
// sequences).
var sequenceMutants = []mutationtest.Mutant{
	{Name: "the retirement never decides a root", Edits: []mutationtest.Edit{
		{File: "../releaseapply/routeprobe.go", From: "\t\t\tif !protected[name] {\n", To: "\t\t\tif !protected[name] && false {\n"}},
		CaughtBy: []string{"TestOkFailFailOkEndsOnTheFourthRelease"},
		Cause:    "did not settle"},
	{Name: "the effects apply over an object their root does not control", Edits: []mutationtest.Edit{
		{File: "../releaseapply/effects.go", From: "ref.UID == root.UID && ref.Name == root.Name {",
			To: "ref.UID == root.UID && ref.Name == root.Name || true {"}},
		CaughtBy: []string{"TestOkFailFailOkEndsOnTheFourthRelease"},
		Cause:    "  adopted: "},
	// The operator's roles let it delete a PodDisruptionBudget: a retirement that sweeps the
	// budgets no root owns deletes the third party's, and only the listing of the cell, not the
	// effect log, can tell.
	{Name: "the retirement sweeps the budgets no root owns", Edits: []mutationtest.Edit{
		{File: "../releaseapply/routeprobe.go", From: "\tcase len(end) > 0:\n\t\treturn a.deleteStep(ctx, env, end[0].name)\n\t}\n\treturn reconcile.Result{}, nil\n}",
			To: "\tcase len(end) > 0:\n\t\treturn a.deleteStep(ctx, env, end[0].name)\n\t}\n" +
				"\tpdbs := a.Dynamic.Resource(schema.GroupVersionResource{Group: \"policy\", Version: \"v1\", Resource: \"poddisruptionbudgets\"}).Namespace(release.Namespace)\n" +
				"\tif list, err := pdbs.List(ctx, metav1.ListOptions{}); err == nil {\n" +
				"\t\tfor _, pdb := range list.Items {\n" +
				"\t\t\tif len(pdb.GetOwnerReferences()) == 0 {\n" +
				"\t\t\t\t_ = pdbs.Delete(ctx, pdb.GetName(), metav1.DeleteOptions{})\n" +
				"\t\t\t}\n\t\t}\n\t}\n\treturn reconcile.Result{}, nil\n}"},
		{File: "../releaseapply/routeprobe.go", From: "\tmetav1 \"k8s.io/apimachinery/pkg/apis/meta/v1\"\n",
			To: "\tmetav1 \"k8s.io/apimachinery/pkg/apis/meta/v1\"\n\t\"k8s.io/apimachinery/pkg/runtime/schema\"\n"}},
		CaughtBy: []string{"TestOkFailFailOkEndsOnTheFourthRelease"},
		Cause:    "  foreign-deleted: "},
}

func TestReleaseSequenceMutationsAreCaught(t *testing.T) {
	mutationtest.RunWith(t, mutationtest.Config{Tags: []string{"kind"}, Parallel: 1, MutantTimeout: 4 * time.Minute,
		// The settle times the sequences log are no failure: the red log shows the oracle's verdict.
		Quiet: []string{"releaseprop: release "}}, sequenceMutants)
}
