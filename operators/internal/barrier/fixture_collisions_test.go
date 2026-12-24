// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The check that keeps the mutants' fixtures apart on the shared API server finds an object
// two fixtures wrote, and only that: a write of one fixture, a read, a refused write, a write
// of no fixture and the definitions every fixture installs are no collision.
func TestFixtureCollisionsAreFound(t *testing.T) {
	line := func(agent, verb string, code int, group, resource, ns, name string) string {
		return `{"stage":"ResponseComplete","verb":"` + verb + `","userAgent":"` + agent + `","objectRef":{"apiGroup":"` + group +
			`","resource":"` + resource + `","namespace":"` + ns + `","name":"` + name + `"},"responseStatus":{"code":` + strconv.Itoa(code) + `}}`
	}
	log := strings.Join([]string{
		line(fixtureAgent("m1"), "create", 201, "", "configmaps", "shared-ns", "same"),
		line(fixtureAgent("m2"), "update", 200, "", "configmaps", "shared-ns", "same"),
		line(fixtureAgent("m1"), "create", 201, "", "configmaps", "m1-ns", "own"),
		line(fixtureAgent("m2"), "get", 200, "", "configmaps", "m1-ns", "own"),
		line(fixtureAgent("m3"), "create", 403, "", "configmaps", "m1-ns", "own"),
		line("kube-apiserver", "update", 200, "", "configmaps", "m1-ns", "own"),
		line(fixtureAgent("m1"), "create", 201, "apiextensions.k8s.io", "customresourcedefinitions", "", "events.barrier.test"),
		line(fixtureAgent("m2"), "create", 201, "apiextensions.k8s.io", "customresourcedefinitions", "", "events.barrier.test"),
	}, "\n")
	got, writers, err := fixtureCollisions(strings.NewReader(log))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/configmaps shared-ns/same by [m1 m2]"}
	if !slices.Equal(got, want) {
		t.Errorf("collisions %q, want %q", got, want)
	}
	if want := []string{"m1", "m2"}; !slices.Equal(writers, want) {
		t.Errorf("fixtures that wrote %q, want %q", writers, want)
	}
}
