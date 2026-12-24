// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The check that keeps the fixtures apart on the shared API server finds what two fixtures
// wrote, and only that: two writes in one namespace, a collection deleted in another's
// namespace or in the platform namespace, the same record or the same cluster-scoped object.
// One fixture's writes, CREATEs by generateName, reads, refused writes and writes of no fixture
// are no collision.
func TestFixtureCollisionsAreFound(t *testing.T) {
	line := func(agent, verb string, code int, group, resource, ns, name string) string {
		return `{"stage":"ResponseComplete","verb":"` + verb + `","userAgent":"` + agent + `","objectRef":{"apiGroup":"` + group +
			`","resource":"` + resource + `","namespace":"` + ns + `","name":"` + name + `"},"responseStatus":{"code":` + strconv.Itoa(code) + `}}`
	}
	log := strings.Join([]string{
		line(fixtureAgent("m1"), "create", 201, "", "configmaps", "m1-a", "x"),
		line(fixtureAgent("m2"), "update", 200, "", "configmaps", "m1-a", "y"),
		line(fixtureAgent("m1"), "create", 201, "", "configmaps", "m1-b", "x"),
		line(fixtureAgent("m3"), "deletecollection", 200, "", "configmaps", "m1-b", ""),
		line(fixtureAgent("m1"), "create", 201, "", "configmaps", platformNamespace, "barrier-m1-env"),
		line(fixtureAgent("m2"), "create", 201, "", "configmaps", platformNamespace, "barrier-m2-env"),
		line(fixtureAgent("m1"), "update", 200, "", "configmaps", platformNamespace, "barrier-env"),
		line(fixtureAgent("m2"), "update", 200, "", "configmaps", platformNamespace, "barrier-env"),
		line(fixtureAgent("m1"), "update", 200, "apiextensions.k8s.io", "customresourcedefinitions", "", "widgets.barrier.test"),
		line(fixtureAgent("m2"), "update", 200, "apiextensions.k8s.io", "customresourcedefinitions", "", "widgets.barrier.test"),
		line(fixtureAgent("m5"), "deletecollection", 200, "", "configmaps", platformNamespace, ""),
		line(fixtureAgent("m6"), "create", 201, "", "namespaces", "", ""),
		line(fixtureAgent("m7"), "create", 201, "", "namespaces", "", ""),
		line(fixtureAgent("m1"), "create", 201, "", "configmaps", "m1-c", "own"),
		line(fixtureAgent("m2"), "get", 200, "", "configmaps", "m1-c", "own"),
		line(fixtureAgent("m4"), "create", 403, "", "configmaps", "m1-c", "own"),
		line("kube-apiserver", "update", 200, "", "configmaps", "m1-c", "own"),
	}, "\n")
	got, writers, err := fixtureCollisions(strings.NewReader(log))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/configmaps loop-runtime-system/barrier-env by [m1 m2]",
		"apiextensions.k8s.io/customresourcedefinitions /widgets.barrier.test by [m1 m2]",
		`every /configmaps in "loop-runtime-system" by [m5]`,
		"namespace m1-a by [m1 m2]",
		"namespace m1-b by [m1 m3]",
	}
	if !slices.Equal(got, want) {
		t.Errorf("collisions %q, want %q", got, want)
	}
	if want := []string{"m1", "m2", "m3", "m5", "m6", "m7"}; !slices.Equal(writers, want) {
		t.Errorf("fixtures that wrote %q, want %q", writers, want)
	}
}
