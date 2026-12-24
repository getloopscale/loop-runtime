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
		{Name: "the startup namespaces are not exempt", Edits: []mutationtest.Edit{{File: "server.go",
			From: "barrier.ExemptNamespaces(c.Namespace, c.StartupNamespaces...)", To: "barrier.ExemptNamespaces(c.Namespace)"}},
			CaughtBy: []string{"TestRegistrationsLetTheBarrierComeBackWhileItIsDown"}},
		{Name: "the exclusion does not take the system creators", Edits: []mutationtest.Edit{{File: "server.go",
			From: "System: cfg.exclusionSystem(), Controllers", To: "System: cfg.ExclusionSystem, Controllers"}},
			CaughtBy: []string{"TestExclusionAdmitsEverySystemCreator"}},
	})
}
