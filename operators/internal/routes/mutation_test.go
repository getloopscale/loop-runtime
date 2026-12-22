// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it, and what they must say (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a replica that installs the root is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if rootNames[name] {", To: "if rootNames[name] && false {"}},
		CaughtBy: []string{"TestRootInstalledOnOneReplicaIsStillRouted"},
		Cause:    "want it routed: traefik-b"},
	{Name: "a replica that has not installed the desired routes is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if !installed[name] {", To: "if !installed[name] && false {"}},
		CaughtBy: []string{"TestReplicaWithoutTheDesiredRoutesIsNotDrained"},
		Cause:    "want it routed: traefik-b has not installed"},
	{Name: "a replica that does not answer is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "raw, err := fetch(ctx, pod)\n\tif err != nil {\n", To: "raw, err := fetch(ctx, pod)\n\tif err != nil {\n\t\treturn nil\n\t}\n\tif false {\n"}},
		CaughtBy: []string{"TestReplicaThatDoesNotAnswerIsNotDrained"},
		Cause:    "want it routed: traefik-b"},
	{Name: "a desired route to the root is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if kind != \"TraefikService\" && ns == namespace && name == root {\n\t\t\t\t\treturn nil, fmt.Errorf(\"%w: IngressRoute", To: "if false {\n\t\t\t\t\treturn nil, fmt.Errorf(\"%w: IngressRoute"}},
		CaughtBy: []string{"TestDesiredRouteToTheRootIsNotDrained", "TestCrossNamespaceRouteToTheRootIsNotDrained"},
		Cause:    "want it routed: IngressRoute app/app"},
	{Name: "a weighted service to the root is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if kind != \"TraefikService\" && ns == namespace && name == root {\n\t\t\t\treturn nil, fmt.Errorf(\"%w: TraefikService", To: "if kind != \"TraefikService\" && ns == namespace && name == root && false {\n\t\t\t\treturn nil, fmt.Errorf(\"%w: TraefikService"}},
		CaughtBy: []string{"TestWeightedServiceToTheRootIsNotDrained"},
		Cause:    "want it routed: TraefikService app/split"},
	{Name: "a replica's router to the root is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if rootNames[local(router.Service)] {", To: "if rootNames[local(router.Service)] && false {"}},
		CaughtBy: []string{"TestReplicaRouterToTheRootIsStillRouted"},
		Cause:    "want it routed: traefik-b"},
	{Name: "the root's names leave out its port names", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if p.Name != \"\" {", To: "if p.Name != \"\" && false {"}},
		CaughtBy: []string{"TestReplicaRouterToTheRootIsStillRouted"},
		Cause:    "want it routed: traefik-b"},
	{Name: "routes of other namespaces are required installed", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if parent != namespace {\n\t\t\t\t\tcontinue", To: "if false {\n\t\t\t\t\tcontinue"}},
		CaughtBy: []string{"TestOtherNamespacesRoutesAreNotRequiredInstalled"},
		Cause:    "another namespace's route held srv-r1's retirement"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
