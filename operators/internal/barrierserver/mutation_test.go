// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrierserver_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each guard of the barrier server's handlers and registrations, broken, makes its own test
// fail (#1296).
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "the cleanup admission keeps the first read of a namespace", Edits: []mutationtest.Edit{{File: "server.go",
			From: "\t\tNamespaces: live,\n", To: "\t\tNamespaces: &firstRead{Reader: live, seen: map[string]*corev1.Namespace{}},\n"}, {File: "server.go",
			From: "// EnvironmentOf maps", To: "type firstRead struct {\n\tclient.Reader\n\tseen map[string]*corev1.Namespace\n}\n\n" +
				"func (r *firstRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {\n" +
				"\tif ns, ok := r.seen[key.Name]; ok {\n\t\tns.DeepCopyInto(obj.(*corev1.Namespace))\n\t\treturn nil\n\t}\n" +
				"\tif err := r.Reader.Get(ctx, key, obj, opts...); err != nil {\n\t\treturn err\n\t}\n" +
				"\tr.seen[key.Name] = obj.(*corev1.Namespace).DeepCopy()\n\treturn nil\n}\n\n// EnvironmentOf maps"}},
			CaughtBy: []string{"TestServerDecidesEachCleanupWriteOnALiveRead"}},
		{Name: "the platform namespaces are not exempt", Edits: []mutationtest.Edit{{File: "server.go",
			From: "barrier.ExemptNamespaces(c.Namespace, c.ExemptNamespaces...)", To: "barrier.ExemptNamespaces(c.Namespace)"}},
			CaughtBy: []string{"TestRegistrationsLetTheBarrierComeBackWhileItIsDown", "TestABarrierDownRefusesOnlyTheTenantsCreates"}},
		{Name: "the cleanup admission is sent the platform's creates", Edits: []mutationtest.Edit{{File: "../barrier/cleanup.go",
			From: "creates.MatchConditions = []admissionregistrationv1.MatchCondition{notExempt, {", To: "creates.MatchConditions = []admissionregistrationv1.MatchCondition{{"}},
			CaughtBy: []string{"TestABarrierDownRefusesOnlyTheTenantsCreates"}},
		{Name: "the cleanup admission exempts a labelled tenant", Edits: []mutationtest.Edit{{File: "../barrier/cleanup.go",
			From: `Expression: fmt.Sprintf("!(request.namespace in [%s])", strings.Join(names, ", "))}`, To: `Expression: fmt.Sprintf("!(request.namespace in [%s]) && request.namespace != 'loop-runtime-acme-shop-production'", strings.Join(names, ", "))}`}},
			CaughtBy: []string{"TestABarrierDownRefusesOnlyTheTenantsCreates"}},
		{Name: "the fence is never called", Edits: []mutationtest.Edit{{File: "server.go",
			From: "configuration(BarrierConfiguration, fence),", To: "configuration(BarrierConfiguration, nil),"}},
			CaughtBy: []string{"TestTheBarrierAnswersEveryReviewUnderParallelCreates"}},
		{Name: "the exclusion does not take the system creators", Edits: []mutationtest.Edit{{File: "server.go",
			From: "System: cfg.exclusionSystem(), Controllers", To: "System: cfg.ExclusionSystem, Controllers"}},
			CaughtBy: []string{"TestExclusionAdmitsEverySystemCreator"}},
		{Name: "the fence and the cleanup admission swap their paths", Edits: []mutationtest.Edit{{File: "server.go",
			From: "mux.Handle(\"POST \"+BarrierPath, fence)\n\tmux.Handle(\"POST \"+CleanupPath, cleanup)", To: "mux.Handle(\"POST \"+BarrierPath, cleanup)\n\tmux.Handle(\"POST \"+CleanupPath, fence)"}},
			CaughtBy: []string{"TestEachPathReachesItsHandler"}},
		{Name: "the exclusion and the scale guard swap their paths", Edits: []mutationtest.Edit{{File: "server.go",
			From: "mux.Handle(\"POST \"+ExclusionPath, exclusive)\n\tmux.Handle(\"POST \"+ScaleGuardPath, guard)", To: "mux.Handle(\"POST \"+ExclusionPath, guard)\n\tmux.Handle(\"POST \"+ScaleGuardPath, exclusive)"}},
			CaughtBy: []string{"TestEachPathReachesItsHandler"}},
	})
}
